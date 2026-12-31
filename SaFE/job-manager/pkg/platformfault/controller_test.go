/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package platformfault

import (
	"context"
	"errors"
	"testing"
	"time"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// The records of the pods are in local time.
var failedAt = time.Date(2027, 1, 8, 8, 0, 0, 0, time.Local)

const preempted = "DisruptionTarget: PreemptionByScheduler (2027-01-08T07:59:50): a higher priority pod"

func workload(kind string, pods ...v1.WorkloadPod) *v1.Workload {
	end := metav1.NewTime(failedAt)
	return &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "train-abc", UID: "u1", Labels: map[string]string{v1.ClusterIdLabel: "c1", v1.UserIdLabel: "user-1", v1.DisplayNameLabel: "train"},
			Annotations: map[string]string{v1.UserNameAnnotation: "someone"}},
		Spec:   v1.WorkloadSpec{Workspace: "ws", GroupVersionKind: v1.GroupVersionKind{Kind: kind}},
		Status: v1.WorkloadStatus{Phase: v1.WorkloadFailed, EndTime: &end, Pods: pods}}
}

func killedRule(causes ...v1.FailureCause) *v1.FaultRule {
	return &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "workload-killed-by-platform"}, Spec: v1.FaultRuleSpec{Severity: v1.AlertSeverityWarning,
		Clusters: v1.SuiteClusterSelector{Names: []string{"c1"}}, Subject: v1.FaultRuleSubject{Kind: v1.FaultSubjectWorkload},
		Workloads: &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.TrainScope, v1.RayScope, v1.AuthoringScope, v1.CICDScope, v1.SandboxScope}},
		Sources:   []v1.FaultSource{{Name: "platform", FailureCause: &v1.FailureCauseSource{Causes: causes}}}}}
}

type test struct {
	*Reconciler
	t  *testing.T
	at time.Time
}

func newTest(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *test {
	scheme := runtime.NewScheme()
	assert.NilError(t, v1.AddToScheme(scheme))
	objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})
	x := &test{t: t, at: failedAt.Add(time.Second)}
	x.Reconciler = &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build(),
		now: func() time.Time { return x.at }}
	return x
}

func (x *test) reconcile() (ctrlruntime.Result, error) {
	return x.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: "train-abc"}})
}

func (x *test) faults() []v1.Fault {
	list := &v1.FaultList{}
	assert.NilError(x.t, x.List(context.Background(), list))
	return list.Items
}

// The Fault has all that is told of the workload, which is recorded once.
func TestAWorkloadThePlatformEnded(t *testing.T) {
	w := workload(common.PytorchJobKind,
		v1.WorkloadPod{PodId: "p0", AdminNodeName: "n0", FailedMessage: "Error, exit 1"},
		v1.WorkloadPod{PodId: "p1", AdminNodeName: "n1", FailedMessage: "DisruptionTarget: DeletionByPodGC (2027-01-08T07:59:55): PodGC: node no longer exists"},
		v1.WorkloadPod{PodId: "p2", AdminNodeName: "n2", FailedMessage: preempted},
	)
	x := newTest(t, interceptor.Funcs{}, w, killedRule(v1.FailurePreempted))
	_, err := x.reconcile()
	assert.NilError(t, err)
	assert.Equal(t, len(x.faults()), 1)
	f := x.faults()[0]
	assert.Equal(t, f.Name, "train-abc-workload-killed-by-platform")
	assert.Equal(t, f.Spec.Message, "the workload failed because it was preempted: a higher priority pod")
	got := *f.Spec.Workload
	assert.Assert(t, got.EndedAt.Time.Equal(failedAt.Add(-10*time.Second)))
	got.EndedAt = metav1.Time{}
	assert.DeepEqual(t, got, v1.FaultWorkload{ClusterName: "c1", ID: "train-abc", UID: "u1", DisplayName: "train", Kind: common.PytorchJobKind, Workspace: "ws",
		OwnerID: "user-1", Owner: "someone", Signal: "platform", Cause: v1.FailurePreempted, NodeName: "n2"})
	assert.Assert(t, f.Spec.Node == nil && f.Spec.Action == "")

	// The engine ends it at once; it is not made again.
	assert.NilError(t, x.Delete(context.Background(), &f))
	_, err = x.reconcile()
	assert.NilError(t, err)
	assert.Equal(t, len(x.faults()), 0)
}

// The cause may come after the failure; it is waited for a minute.
func TestTheCauseIsWaitedFor(t *testing.T) {
	x := newTest(t, interceptor.Funcs{}, workload(common.JobKind, v1.WorkloadPod{PodId: "p0"}), killedRule(v1.FailurePreempted))
	res, err := x.reconcile()
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, causeRetry)

	x.at = failedAt.Add(2 * time.Minute)
	res, err = x.reconcile()
	assert.NilError(t, err)
	assert.Assert(t, res.IsZero())

	x.at = failedAt.Add(30 * time.Second)
	w := &v1.Workload{}
	assert.NilError(t, x.Get(context.Background(), client.ObjectKey{Name: "train-abc"}, w))
	w.Status.Pods[0].FailedMessage = preempted
	assert.NilError(t, x.Update(context.Background(), w))
	_, err = x.reconcile()
	assert.NilError(t, err)
	assert.Equal(t, len(x.faults()), 1)
}

func TestWorkloadsThatAreNotRecorded(t *testing.T) {
	pod := v1.WorkloadPod{PodId: "p0", FailedMessage: preempted}
	with := func(kind string, change func(*v1.Workload)) *v1.Workload {
		w := workload(kind, pod)
		if change != nil {
			change(w)
		}
		return w
	}
	rule := func(change func(*v1.FaultRule)) *v1.FaultRule {
		r := killedRule(v1.FailurePreempted)
		change(r)
		return r
	}
	all := killedRule(v1.FailurePreempted)
	for name, objs := range map[string][]client.Object{
		"a sandbox":                {with(common.SandboxKind, nil), all},
		"a runner of a scale set":  {with(common.CICDEphemeralRunnerKind, nil), all},
		"an OpsJob's":              {with(common.JobKind, func(w *v1.Workload) { w.Labels[v1.OpsJobIdLabel] = "job" }), all},
		"an agent sandbox":         {with(common.RayJobKind, func(w *v1.Workload) { w.Labels["agent-sandbox.io/sandbox-id"] = "s" }), all},
		"a kind the rule leaves":   {with(common.DeploymentKind, nil), all},
		"one that will be retried": {with(common.JobKind, func(w *v1.Workload) { w.Status.Phase = v1.WorkloadRunning }), all},
		"ended after it had failed": {with(common.JobKind, func(w *v1.Workload) {
			w.Status.Pods[0].FailedMessage = "DisruptionTarget: DeletionByPodGC (2027-01-08T08:00:30): x"
		}), all},
		"long ago":        {with(common.JobKind, func(w *v1.Workload) { w.Status.EndTime = &metav1.Time{Time: failedAt.Add(-25 * time.Hour)} }), all},
		"another cause":   {with(common.JobKind, nil), killedRule(v1.FailureNodeLost)},
		"no rule":         {with(common.JobKind, nil)},
		"a disabled rule": {with(common.JobKind, nil), rule(func(r *v1.FaultRule) { r.Spec.Disabled = true })},
		"another cluster": {with(common.JobKind, nil), rule(func(r *v1.FaultRule) { r.Spec.Clusters.Names = []string{"c2"} })},
	} {
		t.Run(name, func(t *testing.T) {
			x := newTest(t, interceptor.Funcs{}, objs...)
			_, err := x.reconcile()
			assert.NilError(t, err)
			assert.Equal(t, len(x.faults()), 0)
		})
	}
}

func TestAFaultThatCannotBeMadeIsTriedAgain(t *testing.T) {
	x := newTest(t, interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return errors.New("refused")
	}}, workload(common.JobKind, v1.WorkloadPod{PodId: "p0", FailedMessage: preempted}), killedRule(v1.FailurePreempted))
	_, err := x.reconcile()
	assert.ErrorContains(t, err, "refused")
	w := &v1.Workload{}
	assert.NilError(t, x.Get(context.Background(), client.ObjectKey{Name: "train-abc"}, w))
	assert.Assert(t, pending(w))
}

func TestFailed(t *testing.T) {
	running, ended := workload(common.JobKind), workload(common.JobKind)
	running.Status.Phase = v1.WorkloadRunning
	p := failed()
	assert.Assert(t, p.Create(event.CreateEvent{Object: ended}), "failed while the job-manager was down")
	assert.Assert(t, !p.Create(event.CreateEvent{Object: running}))
	assert.Assert(t, p.Update(event.UpdateEvent{ObjectOld: running, ObjectNew: ended}))
	assert.Assert(t, !p.Update(event.UpdateEvent{ObjectOld: ended, ObjectNew: ended}))
	assert.Assert(t, !p.Delete(event.DeleteEvent{Object: ended}))
}

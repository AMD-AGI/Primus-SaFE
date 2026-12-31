/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package outcome

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

var t0 = time.Date(2027, 1, 8, 8, 0, 0, 0, time.Local)

type test struct {
	*evaluator
	t    *testing.T
	at   time.Time
	sent map[string][]alert
	err  error
}

func newTest(t *testing.T, objs ...client.Object) *test {
	scheme := runtime.NewScheme()
	assert.NilError(t, v1.AddToScheme(scheme))
	objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}})
	x := &test{t: t, at: t0}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	now := func() time.Time { return x.at }
	x.evaluator = newEvaluator(c, &Tracker{Client: c, now: now, ends: map[types.UID]end{}}, func(_ context.Context, cluster string, alerts []alert) error {
		x.sent[cluster] = alerts
		return x.err
	})
	x.now = now
	return x
}

func (x *test) round(after time.Duration) map[string][]alert {
	x.t.Helper()
	x.at, x.sent = x.at.Add(after), map[string][]alert{}
	assert.NilError(x.t, x.evaluate(context.Background()))
	return x.sent
}

// ended records n workloads that end now.
func (x *test) ended(n int, kind, workspace string, cause v1.OutcomeCause) {
	for range n {
		x.ends.ends[types.UID(fmt.Sprint(len(x.ends.ends)))] = end{cluster: "c1", workspace: workspace, kind: kind, at: x.at, cause: cause}
	}
}

func startFailures() *v1.AlertRule {
	return &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: "ci-runner-start-failures"}, Spec: v1.AlertRuleSpec{Type: v1.AlertRuleOutcome, Severity: v1.AlertSeverityCritical,
		Clusters: v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{}}, Workloads: &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.CICDScope}},
		Outcome: &v1.OutcomeRule{Causes: []v1.OutcomeCause{v1.OutcomeStartFailed}, Window: metav1.Duration{Duration: 10 * time.Minute}, Threshold: 10, Ratio: "0.5"}}}
}

// Ten that failed to start, and more than half of those that ended, make an alert of the workspace, which is reported
// every round until they are ten minutes past, and then its end once.
func TestAnOutcomeRule(t *testing.T) {
	x := newTest(t, startFailures())
	runner := common.CICDEphemeralRunnerKind
	x.ended(9, runner, "ws1", v1.OutcomeStartFailed)
	x.ended(20, common.JobKind, "ws1", v1.OutcomeStartFailed)
	x.ended(10, runner, "ws2", v1.OutcomeStartFailed)
	x.ended(10, runner, "ws2", "")
	assert.Equal(t, len(x.round(0)), 0, "nine, workloads of another type, and half of them")
	x.ended(1, runner, "ws1", v1.OutcomeStartFailed)
	sent := x.round(time.Minute)["c1"]
	assert.Equal(t, len(sent), 1)
	assert.DeepEqual(t, sent[0].Labels, map[string]string{"alertname": "ci-runner-start-failures", "rule": "ci-runner-start-failures", "cluster": "c1", "severity": "critical", "workspace": "ws1"})
	assert.Assert(t, sent[0].EndsAt == nil)
	began := sent[0].StartsAt
	sent = x.round(time.Minute)["c1"]
	assert.Assert(t, sent[0].StartsAt.Equal(began))

	x.err = errors.New("not reached")
	assert.Assert(t, x.round(10 * time.Minute)["c1"][0].EndsAt != nil)
	x.err = nil
	assert.Assert(t, x.round(time.Minute)["c1"][0].EndsAt != nil, "the end is reported again")
	assert.Equal(t, len(x.round(time.Minute)), 0)
}

func TestOverridesAndDisabledRules(t *testing.T) {
	rule, three, yes := startFailures(), int32(3), true
	rule.Spec.Outcome.Ratio = ""
	rule.Spec.Overrides = []v1.AlertRuleOverride{{Clusters: []string{"c1"}, Threshold: &three}}
	x := newTest(t, rule)
	x.ended(3, common.CICDEphemeralRunnerKind, "ws1", v1.OutcomeStartFailed)
	assert.Equal(t, len(x.round(time.Second)["c1"]), 1)
	assert.NilError(t, x.client.Get(context.Background(), client.ObjectKeyFromObject(rule), rule))
	rule.Spec.Overrides[0].Disabled = &yes
	assert.NilError(t, x.client.Update(context.Background(), rule))
	assert.Assert(t, x.round(time.Second)["c1"][0].EndsAt != nil)
}

func TestTheTracker(t *testing.T) {
	workload := func(name string, phase v1.WorkloadPhase, ago time.Duration, pods ...v1.WorkloadPod) *v1.Workload {
		at := metav1.NewTime(t0.Add(-ago))
		return &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: map[string]string{v1.ClusterIdLabel: "c1"}},
			Spec: v1.WorkloadSpec{Workspace: "ws", GroupVersionKind: v1.GroupVersionKind{Kind: common.SandboxKind}}, Status: v1.WorkloadStatus{Phase: phase, EndTime: &at, Pods: pods}}
	}
	ran := v1.WorkloadPod{StartTime: "2027-01-08T07:00:00"}
	evicted := v1.WorkloadPod{StartTime: "2027-01-08T07:00:00", FailedMessage: "Evicted, The node was low on resource: memory"}
	x := newTest(t, workload("never-started", v1.WorkloadFailed, 0), workload("evicted", v1.WorkloadFailed, 0, evicted), workload("failed", v1.WorkloadFailed, 0, ran),
		workload("done", v1.WorkloadSucceeded, 0, ran), workload("running", v1.WorkloadRunning, 0, ran), workload("old", v1.WorkloadFailed, 25*time.Hour))
	for name, want := range map[string]struct {
		cause   v1.OutcomeCause
		tracked bool
		again   bool
	}{"never-started": {v1.OutcomeStartFailed, true, false}, "evicted": {"evicted", true, false}, "failed": {"", true, true}, "done": {"", true, false},
		"running": {}, "old": {}, "gone": {}} {
		res, err := x.ends.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: name}})
		assert.NilError(t, err)
		e, ok := x.ends.ends[types.UID(name)]
		assert.Equal(t, ok, want.tracked, name)
		assert.Equal(t, e.cause, want.cause, name)
		assert.Equal(t, res.RequeueAfter > 0, want.again, name)
	}
	x.at = t0.Add(25 * time.Hour)
	assert.Equal(t, len(x.ends.since(t0)), 0)
	assert.Equal(t, len(x.ends.ends), 0, "forgotten")

	p := ended()
	running, done := workload("a", v1.WorkloadRunning, 0), workload("a", v1.WorkloadStopped, 0)
	assert.Assert(t, p.Create(event.CreateEvent{Object: done}) && !p.Create(event.CreateEvent{Object: running}))
	assert.Assert(t, p.Update(event.UpdateEvent{ObjectOld: running, ObjectNew: done}) && !p.Update(event.UpdateEvent{ObjectOld: done, ObjectNew: done}))
	assert.Assert(t, !p.Delete(event.DeleteEvent{Object: done}))
}

func TestStart(t *testing.T) {
	x := newTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.NilError(t, x.Start(ctx))
	assert.Assert(t, x.NeedLeaderElection())
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
)

func ttlScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func intPtr(i int) *int { return &i }

func TestWorkloadTTLChangePredicateCreate(t *testing.T) {
	p := WorkloadTTLChangePredicate{}

	// Ended workload -> true.
	ended := &v1.Workload{}
	ended.Status.Phase = v1.WorkloadFailed
	assert.Equal(t, p.Create(event.CreateEvent{Object: ended}), true)

	// Timeout set -> true.
	tw := &v1.Workload{}
	tw.Spec.Timeout = intPtr(60)
	assert.Equal(t, p.Create(event.CreateEvent{Object: tw}), true)

	// Neither -> false.
	assert.Equal(t, p.Create(event.CreateEvent{Object: &v1.Workload{}}), false)

	// Wrong type -> false.
	assert.Equal(t, p.Create(event.CreateEvent{Object: &corev1.Pod{}}), false)
}

func TestWorkloadTTLChangePredicateUpdate(t *testing.T) {
	p := WorkloadTTLChangePredicate{}

	oldW := &v1.Workload{}
	newW := &v1.Workload{}
	newW.Status.Phase = v1.WorkloadFailed
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: oldW, ObjectNew: newW}), true)

	// Timeout value changed -> true.
	o2 := &v1.Workload{}
	n2 := &v1.Workload{}
	n2.Spec.Timeout = intPtr(30)
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: o2, ObjectNew: n2}), true)

	// No relevant change -> false.
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: &v1.Workload{}, ObjectNew: &v1.Workload{}}), false)

	// Wrong types -> false.
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: &corev1.Pod{}, ObjectNew: &corev1.Pod{}}), false)
}

func TestTTLReconcileNotFound(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).Build()
	r := &WorkloadTTLController{Client: cl}
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{
		NamespacedName: ctrlclient.ObjectKey{Name: "missing"},
	})
	assert.NilError(t, err)
}

func TestTTLHandleEndedExpiredDeletes(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadFailed
	w.Status.EndTime = &metav1.Time{Time: time.Now().Add(-100 * time.Second)}
	w.Spec.TTLSecondsAfterFinished = intPtr(10)
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := &WorkloadTTLController{Client: cl}

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, time.Duration(0))

	// Workload should be deleted.
	got := &v1.Workload{}
	gErr := cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got)
	assert.Assert(t, gErr != nil)
}

func TestTTLHandleEndedNotExpiredRequeues(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadFailed
	w.Status.EndTime = &metav1.Time{Time: time.Now()}
	w.Spec.TTLSecondsAfterFinished = intPtr(3600)
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := &WorkloadTTLController{Client: cl}

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > 0)
}

func TestTTLHandleTimeoutStopsAndDeletes(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Timeout = intPtr(1)
	w.Status.StartTime = &metav1.Time{Time: time.Now().Add(-10 * time.Second)}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(ttlScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	r := &WorkloadTTLController{Client: cl}

	_, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
}

func TestTTLHandleStartTimeNil(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Timeout = intPtr(60)
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := &WorkloadTTLController{Client: cl}

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, time.Duration(0))
}

func TestTTLHandlePendingTimeoutRequeues(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Timeout = intPtr(3600)
	w.Status.StartTime = &metav1.Time{Time: time.Now()}
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := &WorkloadTTLController{Client: cl}

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > 0)
}

func TestTTLDeleteWorkloadNotFound(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).Build()
	r := &WorkloadTTLController{Client: cl}
	// Deleting a non-existent workload is treated as success (IgnoreNotFound).
	err := r.deleteWorkload(context.Background(), &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "ghost"}})
	assert.NilError(t, err)
}

// timeoutPod is a running pod of workload job-1 carrying the timeout annotation set at create.
func timeoutPod(name, timeout string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "ns",
		Labels: map[string]string{v1.WorkloadIdLabel: "job-1"},
	}}
	if timeout != "" {
		pod.Annotations = map[string]string{v1.WorkloadTimeoutSecondsAnnotation: timeout}
	}
	pod.Status.Phase = corev1.PodRunning
	return pod
}

func timeoutWorkload(kind string, timeout int) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "job-1"}}
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: kind}
	w.Spec.Timeout = intPtr(timeout)
	w.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	v1.SetLabel(w, v1.ClusterIdLabel, "c1")
	return w
}

func timeoutController(t *testing.T, pods ...*corev1.Pod) (*WorkloadTTLController, *k8sfake.Clientset) {
	t.Helper()
	objects := make([]runtime.Object, len(pods))
	for i := range pods {
		objects[i] = pods[i]
	}
	cs := k8sfake.NewSimpleClientset(objects...)
	sets := &syncer.ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", cs))
	mgr := commonutils.NewObjectManager()
	assert.NilError(t, mgr.Add("c1", sets))
	return &WorkloadTTLController{clusterClientSets: mgr}, cs
}

func podTimeout(t *testing.T, cs *k8sfake.Clientset, name string) (string, bool) {
	t.Helper()
	got, err := cs.CoreV1().Pods("ns").Get(context.Background(), name, metav1.GetOptions{})
	assert.NilError(t, err)
	v, found := got.Annotations[v1.WorkloadTimeoutSecondsAnnotation]
	return v, found
}

// A changed timeout, shorter or longer, is written to the running pods. A pod that has already
// ended, and a pod of another workload, are left.
func TestSyncPodTimeoutsRewritesRunningPods(t *testing.T) {
	running := timeoutPod("master-0", "2400")
	ended := timeoutPod("worker-failed", "2400")
	ended.Status.Phase = corev1.PodFailed
	other := timeoutPod("other", "2400")
	other.Labels = map[string]string{v1.WorkloadIdLabel: "job-2"}

	r, cs := timeoutController(t, running, ended, other)
	r.syncPodTimeouts(context.Background(), timeoutWorkload(common.PytorchJobKind, 224))
	v, _ := podTimeout(t, cs, "master-0")
	assert.Equal(t, v, "224")
	v, _ = podTimeout(t, cs, "worker-failed")
	assert.Equal(t, v, "2400")
	v, _ = podTimeout(t, cs, "other")
	assert.Equal(t, v, "2400")

	r.syncPodTimeouts(context.Background(), timeoutWorkload(common.PytorchJobKind, 7200))
	v, _ = podTimeout(t, cs, "master-0")
	assert.Equal(t, v, "7200")
}

// A workload whose timeout was removed no longer declares one, and a pod without the annotation
// is not given one.
func TestSyncPodTimeoutsRemovesTheAnnotation(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"), timeoutPod("worker-0", ""))
	r.syncPodTimeouts(context.Background(), timeoutWorkload(common.PytorchJobKind, 0))
	_, found := podTimeout(t, cs, "master-0")
	assert.Equal(t, found, false)
	_, found = podTimeout(t, cs, "worker-0")
	assert.Equal(t, found, false)
}

// A long-running kind declares no timeout, and a workload that has not started has no pods to update.
func TestSyncPodTimeoutsSkipsOtherCases(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	r.syncPodTimeouts(context.Background(), timeoutWorkload(common.DeploymentKind, 224))
	v, _ := podTimeout(t, cs, "master-0")
	assert.Equal(t, v, "2400")

	pending := timeoutWorkload(common.PytorchJobKind, 224)
	pending.Status.StartTime = nil
	r.syncPodTimeouts(context.Background(), pending)
	v, _ = podTimeout(t, cs, "master-0")
	assert.Equal(t, v, "2400")
}

// A MonarchJob's client pod follows the timeout; its mesh pods declare none.
func TestSyncPodTimeoutsMonarchJobClientOnly(t *testing.T) {
	mesh := timeoutPod("mesh-0", "")
	mesh.Labels[syncer.MonarchMeshLabel] = "mesh-1"

	r, cs := timeoutController(t, timeoutPod("client-0", "2400"), mesh)
	assert.Equal(t, r.syncPodTimeouts(context.Background(), timeoutWorkload(common.MonarchJob, 224)), true)
	v, _ := podTimeout(t, cs, "client-0")
	assert.Equal(t, v, "224")
	_, found := podTimeout(t, cs, "mesh-0")
	assert.Equal(t, found, false)
}

// A TorchFT lighthouse pod is a long-running Deployment and is given no timeout; a worker pod is.
func TestSyncPodTimeoutsSkipsTheTorchFTLighthouse(t *testing.T) {
	lighthouse := timeoutPod("lighthouse", "")
	lighthouse.Labels[v1.GroupIdLabel] = torchFTLighthouseGroupId
	worker := timeoutPod("worker", "")
	worker.Labels[v1.GroupIdLabel] = "1"

	r, cs := timeoutController(t, lighthouse, worker)
	assert.Equal(t, r.syncPodTimeouts(context.Background(), timeoutWorkload(common.TorchFTKind, 224)), true)
	_, found := podTimeout(t, cs, "lighthouse")
	assert.Equal(t, found, false)
	v, _ := podTimeout(t, cs, "worker")
	assert.Equal(t, v, "224")
}

// A pod of a previous workload with the same id is left; a pod carrying the adopted uid is updated.
func TestSyncPodTimeoutsSkipsAnotherWorkloadUid(t *testing.T) {
	stale := timeoutPod("stale", "2400")
	stale.Labels[v1.WorkloadUidLabel] = "old-uid"
	current := timeoutPod("current", "2400")
	current.Labels[v1.WorkloadUidLabel] = "new-uid"
	adopted := timeoutPod("adopted", "2400")
	adopted.Labels[v1.WorkloadUidLabel] = "adopt-uid"

	w := timeoutWorkload(common.PytorchJobKind, 224)
	w.UID = "new-uid"
	v1.SetAnnotation(w, v1.WorkloadAdoptUidAnnotation, "adopt-uid")
	r, cs := timeoutController(t, stale, current, adopted)
	assert.Equal(t, r.syncPodTimeouts(context.Background(), w), true)
	for name, want := range map[string]string{"stale": "2400", "current": "224", "adopted": "224"} {
		v, _ := podTimeout(t, cs, name)
		assert.Equal(t, v, want, name)
	}
}

// A pass that could not update a pod is repeated after podTimeoutSyncRetry, and no later than the timeout.
func TestTTLHandleRetriesAnIncompleteSync(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	cs.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("patch refused")
	})

	res, err := r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, 3600))
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, podTimeoutSyncRetry)

	res, err = r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, 70))
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > 0 && res.RequeueAfter <= 10*time.Second)

	res, err = r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, 0))
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, podTimeoutSyncRetry)
}

// A workload whose timeout is already reached is stopped without a pass over its pods.
func TestTTLHandleTimedOutSkipsTheSync(t *testing.T) {
	w := timeoutWorkload(common.PytorchJobKind, 30)
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	r.Client = ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).Build()

	_, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, len(cs.Actions()), 0)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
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
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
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

	// Pending timeout set -> true.
	pw := &v1.Workload{}
	pw.Spec.PendingTimeout = intPtr(60)
	assert.Equal(t, p.Create(event.CreateEvent{Object: pw}), true)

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

	// Pending timeout value changed -> true.
	o3 := &v1.Workload{}
	n3 := &v1.Workload{}
	n3.Spec.PendingTimeout = intPtr(30)
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: o3, ObjectNew: n3}), true)

	// Scheduled start changed on a workload with a pending timeout -> true.
	o4 := &v1.Workload{}
	o4.Spec.PendingTimeout = intPtr(600)
	n4 := o4.DeepCopy()
	n4.Spec.CronJobs = []v1.CronJob{{Schedule: "2030-01-01T00:00:00.000Z", Action: v1.CronStart}}
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: o4, ObjectNew: n4}), true)

	// Scheduled start changed without a pending timeout -> false.
	o5 := &v1.Workload{}
	n5 := &v1.Workload{}
	n5.Spec.CronJobs = []v1.CronJob{{Schedule: "2030-01-01T00:00:00.000Z", Action: v1.CronStart}}
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: o5, ObjectNew: n5}), false)

	// No relevant change -> false.
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: &v1.Workload{}, ObjectNew: &v1.Workload{}}), false)

	// Wrong types -> false.
	assert.Equal(t, p.Update(event.UpdateEvent{ObjectOld: &corev1.Pod{}, ObjectNew: &corev1.Pod{}}), false)
}

func TestTTLReconcileNotFound(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).Build()
	r := newWorkloadTTLController(cl, nil)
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
	r := newWorkloadTTLController(cl, nil)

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
	r := newWorkloadTTLController(cl, nil)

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
	r := newWorkloadTTLController(cl, nil)

	_, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
}

func TestTTLHandleQueuedPastPendingTimeoutStopsAndDeletes(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w", CreationTimestamp: metav1.Time{Time: time.Now().Add(-10 * time.Second)}}}
	w.Spec.PendingTimeout = intPtr(1)
	cl := ctrlfake.NewClientBuilder().
		WithScheme(ttlScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	r := newWorkloadTTLController(cl, nil)

	_, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, w.Status.Phase, v1.WorkloadStopped)
	assert.Equal(t, v1.GetAnnotation(w, v1.WorkloadStopReasonAnnotation), "pending_timeout")
	err = cl.Get(context.Background(), ctrlclient.ObjectKeyFromObject(w), &v1.Workload{})
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestTTLHandleQueuedWithinPendingTimeoutRequeues(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", CreationTimestamp: metav1.Now()}}
	w.Spec.PendingTimeout = intPtr(3600)
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := newWorkloadTTLController(cl, nil)

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > 0)
	assert.Equal(t, w.Status.Phase, v1.WorkloadPhase(""))
}

func TestTTLHandlePendingTimeoutWaitsForScheduledStart(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w", CreationTimestamp: metav1.Time{Time: time.Now().Add(-10 * time.Minute)}}}
	w.Spec.PendingTimeout = intPtr(600)
	w.Spec.CronJobs = []v1.CronJob{{
		Schedule: time.Now().UTC().Add(2 * time.Hour).Format(timeutil.TimeRFC3339Milli), Action: v1.CronStart}}
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := newWorkloadTTLController(cl, nil)

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > time.Hour)
	assert.Equal(t, w.Status.Phase, v1.WorkloadPhase(""))
}

func TestTTLHandleStartedIgnoresPendingTimeout(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w", CreationTimestamp: metav1.Time{Time: time.Now().Add(-time.Hour)}}}
	w.Spec.PendingTimeout = intPtr(1)
	w.Status.Phase = v1.WorkloadRunning
	w.Status.StartTime = &metav1.Time{Time: time.Now()}
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := newWorkloadTTLController(cl, nil)

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, time.Duration(0))
	assert.Equal(t, w.Status.Phase, v1.WorkloadRunning)
}

func TestTTLHandleStartTimeNil(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Timeout = intPtr(60)
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := newWorkloadTTLController(cl, nil)

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, time.Duration(0))
}

func TestTTLHandlePendingTimeoutRequeues(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Timeout = intPtr(3600)
	w.Status.StartTime = &metav1.Time{Time: time.Now()}
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(w).Build()
	r := newWorkloadTTLController(cl, nil)

	res, err := r.handle(context.Background(), w)
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > 0)
}

func TestTTLDeleteWorkloadNotFound(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).Build()
	r := newWorkloadTTLController(cl, nil)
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
	w.Spec.Workspace = "ns"
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: kind}
	w.Spec.Timeout = intPtr(timeout)
	w.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	v1.SetLabel(w, v1.ClusterIdLabel, "c1")
	return w
}

func timeoutController(t *testing.T, pods ...*corev1.Pod) (*WorkloadTTLController, *k8sfake.Clientset) {
	t.Helper()
	r, cs, _ := timeoutControllerWithJobs(t, true, nil, pods...)
	return r, cs
}

// timeoutJob is a PyTorchJob of workload job-1 whose Master and Worker pod templates carry the
// timeout annotation set at create.
func timeoutJob(name, timeout string) *unstructured.Unstructured {
	template := func() map[string]interface{} {
		metadata := map[string]interface{}{}
		if timeout != "" {
			metadata["annotations"] = map[string]interface{}{v1.WorkloadTimeoutSecondsAnnotation: timeout}
		}
		return map[string]interface{}{"template": map[string]interface{}{"metadata": metadata}}
	}
	job := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"pytorchReplicaSpecs": map[string]interface{}{
			"Master": template(), "Worker": template(),
		}},
	}}
	job.SetGroupVersionKind(pyTorchJobGVK)
	job.SetName(name)
	job.SetNamespace("ns")
	job.SetLabels(map[string]string{v1.WorkloadIdLabel: "job-1"})
	return job
}

// mergeInto applies a JSON merge patch to dst.
func mergeInto(dst, patch map[string]interface{}) {
	for k, v := range patch {
		child, isMap := v.(map[string]interface{})
		switch {
		case v == nil:
			delete(dst, k)
		case isMap:
			current, ok := dst[k].(map[string]interface{})
			if !ok {
				current = map[string]interface{}{}
				dst[k] = current
			}
			mergeInto(current, child)
		default:
			dst[k] = v
		}
	}
}

// timeoutControllerWithJobs is a controller whose data plane holds the pods and the PyTorchJobs.
// Without served, the data plane has no PyTorchJob kind. The returned func reads a job's timeout
// annotation in the pod template of a replica type.
func timeoutControllerWithJobs(t *testing.T, served bool, jobs []*unstructured.Unstructured,
	pods ...*corev1.Pod) (*WorkloadTTLController, *k8sfake.Clientset, func(name, replicaType string) (string, bool)) {
	t.Helper()
	objects := make([]runtime.Object, len(pods))
	for i := range pods {
		objects[i] = pods[i]
	}
	cs := k8sfake.NewSimpleClientset(objects...)

	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet {
			selector, err := labels.Parse(req.URL.Query().Get("labelSelector"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(pyTorchJobGVK.GroupVersion().WithKind("PyTorchJobList"))
			for _, job := range jobs {
				if selector.Matches(labels.Set(job.GetLabels())) {
					list.Items = append(list.Items, *job)
				}
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		name := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		for _, job := range jobs {
			if job.GetName() != name {
				continue
			}
			patch := map[string]interface{}{}
			if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mergeInto(job.Object, patch)
			_ = json.NewEncoder(w).Encode(job)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(apierrors.NewNotFound(schema.GroupResource{Resource: "pytorchjobs"}, name).ErrStatus)
	}))
	t.Cleanup(server.Close)
	dynamicClient, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	assert.NilError(t, err)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{pyTorchJobGVK.GroupVersion()})
	if served {
		mapper.Add(pyTorchJobGVK, meta.RESTScopeNamespace)
	}
	factory := commonclient.NewClientFactoryForTestWithInformer("c1", cs)
	factory.AttachDynamicClientForTest(dynamicClient)
	factory.AttachMapperForTest(mapper)
	sets := &syncer.ClusterClientSets{}
	sets.SetClientFactory(factory)
	mgr := commonutils.NewObjectManager()
	assert.NilError(t, mgr.Add("c1", sets))

	templateTimeout := func(name, replicaType string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, job := range jobs {
			if job.GetName() == name {
				v, found, _ := unstructured.NestedString(job.Object, "spec", "pytorchReplicaSpecs", replicaType,
					"template", "metadata", "annotations", v1.WorkloadTimeoutSecondsAnnotation)
				return v, found
			}
		}
		return "", false
	}
	return newWorkloadTTLController(nil, mgr), cs, templateTimeout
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

// A pass that could not update a pod hands the workload back to be reconciled again; the
// reconcile itself is requeued for the timeout only.
func TestTTLHandleRetriesAnIncompleteSync(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	cs.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("patch refused")
	})

	res, err := r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, 3600))
	assert.NilError(t, err)
	assert.Assert(t, res.RequeueAfter > podTimeoutSyncRetry)
	select {
	case e := <-r.syncRetries:
		assert.Equal(t, e.Object.GetName(), "job-1")
	case <-time.After(5 * time.Second):
		t.Fatal("the incomplete pass was not handed back")
	}

	res, err = r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, 0))
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter, time.Duration(0))
	select {
	case <-r.syncRetries:
	case <-time.After(5 * time.Second):
		t.Fatal("the incomplete pass was not handed back")
	}
}

// The reconcile returns while the data plane has not answered, and the pods end at the timeout of
// the latest reconcile.
func TestTTLHandleDoesNotWaitForTheSync(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	release := make(chan struct{})
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		return false, nil, nil
	})

	for _, timeout := range []int{224, 300} {
		_, err := r.handle(context.Background(), timeoutWorkload(common.PytorchJobKind, timeout))
		assert.NilError(t, err)
	}
	r.syncMu.Lock()
	_, running := r.syncing["job-1"]
	r.syncMu.Unlock()
	assert.Equal(t, running, true)

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, _ := podTimeout(t, cs, "master-0"); v == "300" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pod does not state the latest timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A cluster whose data-plane client is not valid is not requested, and the pass is incomplete.
func TestSyncPodTimeoutsSkipsAnInvalidClient(t *testing.T) {
	r, cs := timeoutController(t, timeoutPod("master-0", "2400"))
	sets, err := syncer.GetClusterClientSets(r.clusterClientSets, "c1")
	assert.NilError(t, err)
	sets.ClientFactory().SetValid(false, "unreachable")

	assert.Equal(t, r.syncPodTimeouts(context.Background(), timeoutWorkload(common.PytorchJobKind, 224)), false)
	assert.Equal(t, len(cs.Actions()), 0)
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

// A changed timeout is written to the pod templates of the workload's PyTorchJobs, so a pod created
// later states it; a removed timeout is removed. A PyTorchJob of a previous workload with the same
// id, and one of another workload, are left.
func TestSyncPodTimeoutsRewritesThePodTemplates(t *testing.T) {
	stale := timeoutJob("stale", "2400")
	stale.SetLabels(map[string]string{v1.WorkloadIdLabel: "job-1", v1.WorkloadUidLabel: "old-uid"})
	other := timeoutJob("other", "2400")
	other.SetLabels(map[string]string{v1.WorkloadIdLabel: "job-2"})
	jobs := []*unstructured.Unstructured{timeoutJob("job-1", "2400"), timeoutJob("bare", ""), stale, other}
	r, _, templateTimeout := timeoutControllerWithJobs(t, true, jobs)

	sync := func(timeout int) {
		w := timeoutWorkload(common.PytorchJobKind, timeout)
		w.UID = "new-uid"
		assert.Equal(t, r.syncPodTimeouts(context.Background(), w), true)
	}
	for _, timeout := range []string{"224", "7200"} {
		seconds, err := strconv.Atoi(timeout)
		assert.NilError(t, err)
		sync(seconds)
		for _, name := range []string{"job-1", "bare"} {
			for _, replicaType := range []string{"Master", "Worker"} {
				v, _ := templateTimeout(name, replicaType)
				assert.Equal(t, v, timeout, name+" "+replicaType)
			}
		}
		for _, name := range []string{"stale", "other"} {
			v, _ := templateTimeout(name, "Master")
			assert.Equal(t, v, "2400", name)
		}
	}

	sync(0)
	for _, name := range []string{"job-1", "bare"} {
		_, found := templateTimeout(name, "Worker")
		assert.Equal(t, found, false, name)
	}
}

// A data plane without the PyTorchJob kind has no pod template to rewrite, and the pass completes.
func TestSyncPodTimeoutsWithoutThePyTorchJobKind(t *testing.T) {
	r, cs, _ := timeoutControllerWithJobs(t, false, nil, timeoutPod("master-0", "2400"))
	assert.Equal(t, r.syncPodTimeouts(context.Background(), timeoutWorkload(common.PytorchJobKind, 224)), true)
	v, _ := podTimeout(t, cs, "master-0")
	assert.Equal(t, v, "224")
}

// Only a workload whose pods are created from a PyTorchJob has its pod templates rewritten.
func TestSyncPodTimeoutsTemplatesPerKind(t *testing.T) {
	for kind, want := range map[string]string{
		common.PytorchJobKind: "224", common.AuthoringKind: "224", common.UnifiedJobKind: "224",
		common.TorchFTKind: "224", common.JobKind: "2400", common.SandboxKind: "2400", common.MonarchJob: "2400",
	} {
		jobs := []*unstructured.Unstructured{timeoutJob("job-1", "2400")}
		r, _, templateTimeout := timeoutControllerWithJobs(t, true, jobs)
		assert.Equal(t, r.syncPodTimeouts(context.Background(), timeoutWorkload(kind, 224)), true, kind)
		v, _ := templateTimeout("job-1", "Master")
		assert.Equal(t, v, want, kind)
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/golang/mock/gomock"
	"github.com/spf13/viper"
	tassert "github.com/stretchr/testify/assert"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// clientSetsWith returns a client set backed by an empty fake kubernetes client.
func clientSetsWith() *ClusterClientSets {
	cs := k8sfake.NewSimpleClientset()
	return &ClusterClientSets{
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c", cs),
	}
}

// setupTestScheme creates a scheme with required types for testing.
func setupTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = v1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return scheme
}

func TestGetK8sNodeFound(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	cs := k8sfake.NewSimpleClientset(node)
	clientSets := &ClusterClientSets{
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c", cs),
	}
	r := &SyncerReconciler{}
	got, err := r.getK8sNode(context.Background(), clientSets, "node-1")
	assert.NilError(t, err)
	assert.Equal(t, got.Name, "node-1")
}

func TestGetK8sNodeNotFound(t *testing.T) {
	clientSets := clientSetsWith()
	r := &SyncerReconciler{}
	_, err := r.getK8sNode(context.Background(), clientSets, "missing")
	assert.Assert(t, err != nil)
}

func TestGetK8sNodeEmptyName(t *testing.T) {
	r := &SyncerReconciler{}
	// Empty node name -> returns an empty node without touching the client.
	node, err := r.getK8sNode(context.Background(), nil, "")
	assert.NilError(t, err)
	assert.Assert(t, node != nil)
}

func TestDeletePodForceDelete(t *testing.T) {
	cs := k8sfake.NewSimpleClientset()
	clientSets := &ClusterClientSets{
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c", cs),
	}
	r := &SyncerReconciler{}

	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	obj.SetName("p1")
	obj.SetNamespace("ns")
	old := metav1.NewTime(time.Now().Add(-time.Duration(ForceDeleteDelaySeconds+60) * time.Second))
	obj.SetDeletionTimestamp(&old)

	// Old deletion timestamp -> force delete path (pod absent -> NotFound ignored).
	res, err := r.deletePod(context.Background(), obj, nil, clientSets)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter.Nanoseconds(), int64(0))
}

func TestDeletePodNilObject(t *testing.T) {
	r := &SyncerReconciler{}
	res, err := r.deletePod(context.Background(), nil, nil, nil)
	assert.NilError(t, err)
	assert.Equal(t, res.RequeueAfter.Nanoseconds(), int64(0))
}

func TestDeletePodRecentDeletionRequeues(t *testing.T) {
	r := &SyncerReconciler{}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	now := metav1.NewTime(time.Now())
	obj.SetDeletionTimestamp(&now)
	res, err := r.deletePod(context.Background(), obj, nil, nil)
	assert.NilError(t, err)
	// Recently-deleted pod -> requeue, not yet force-deleted.
	assert.Assert(t, res.RequeueAfter > 0)
}

func TestConvertPodFromUnstructured(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]interface{}{"name": "p1"},
		"status":     map[string]interface{}{"phase": "Running"},
	}}
	pod := convertPodFromUnstructured(obj)
	assert.Assert(t, pod != nil)
	assert.Equal(t, pod.Name, "p1")
	assert.Equal(t, string(pod.Status.Phase), "Running")

	// Failed pod hits the failure-logging branch.
	failed := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]interface{}{"name": "p2"},
		"status":     map[string]interface{}{"phase": "Failed"},
	}}
	pod2 := convertPodFromUnstructured(failed)
	assert.Assert(t, pod2 != nil)
	assert.Equal(t, string(pod2.Status.Phase), "Failed")
}

func TestUpdateCICDScalingRunnerSetPhase(t *testing.T) {
	mkPod := func(phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appComponent: scaleSetListener}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}

	w := &v1.Workload{}
	updateCICDScalingRunnerSetPhase(w, mkPod(corev1.PodPending))
	assert.Assert(t, w.Status.StartTime == nil)

	// The runner set starts when its listener first runs.
	updateCICDScalingRunnerSetPhase(w, mkPod(corev1.PodRunning))
	assert.Equal(t, string(w.Status.Phase), string(v1.WorkloadRunning))
	assert.Assert(t, w.Status.StartTime != nil)

	updateCICDScalingRunnerSetPhase(w, mkPod(corev1.PodPending))
	assert.Equal(t, string(w.Status.Phase), string(v1.WorkloadPending))

	updateCICDScalingRunnerSetPhase(w, mkPod(corev1.PodSucceeded))
	assert.Equal(t, string(w.Status.Phase), string(v1.WorkloadNotReady))

	// Pod without the listener label is ignored.
	w2 := &v1.Workload{}
	updateCICDScalingRunnerSetPhase(w2, &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}})
	assert.Equal(t, string(w2.Status.Phase), "")
}

// A listener pod whose recorded detail is already current, as after a status write that
// reached the DB but not the stored object, still writes the phase and the start time of
// its runner set.
func TestUpdateAdminWorkloadByPodStartsRunnerSetOfCurrentDetail(t *testing.T) {
	pod := boundPod("listener", corev1.PodRunning)
	pod.Labels = map[string]string{appComponent: scaleSetListener}
	podStarted := metav1.NewTime(time.Now().Add(-time.Minute))
	pod.Status.StartTime = &podStarted
	w := stagedPodWorkload("cluster-runner-set", 1, "")
	w.Status.ExternalExecution = nil
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.CICDScaleRunnerSetKind}
	w.Status.Pods = []v1.WorkloadPod{{
		PodId: pod.Name, Phase: corev1.PodRunning, AdminNodeName: pod.Spec.NodeName,
		HostIp: pod.Status.HostIP, StartTime: podStartTime(pod),
	}}
	w.Status.Nodes = [][]string{{pod.Spec.NodeName}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getAdminWorkloadAndSyncPod",
		func(_ *SyncerReconciler, ctx context.Context, _ *ClusterClientSets, _ *corev1.Pod, _ *resourceMessage) (*v1.Workload, error) {
			got := &v1.Workload{}
			return got, cl.Get(ctx, ctrlclient.ObjectKey{Name: w.Name}, got)
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getK8sNode",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, name string) (*corev1.Node, error) {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.NodeIdLabel: name}}}, nil
		})

	sync := func() *v1.Workload {
		t.Helper()
		_, err := r.updateAdminWorkloadByPod(context.Background(), clientSetsWith(), podObject(t, pod),
			&resourceMessage{workloadId: w.Name, name: pod.Name, dispatchCount: 1})
		assert.NilError(t, err)
		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: w.Name}, got))
		return got
	}
	got := sync()
	assert.Equal(t, got.Status.Phase, v1.WorkloadRunning)
	assert.Assert(t, got.Status.StartTime != nil)
	assert.Equal(t, len(got.Status.Pods), 1)

	// The same event again changes nothing.
	again := sync()
	assert.Equal(t, again.ResourceVersion, got.ResourceVersion)
	assert.Assert(t, again.Status.StartTime.Equal(got.Status.StartTime))
}

func TestCompareRayJobPodPriority(t *testing.T) {
	running := v1.WorkloadPod{Phase: corev1.PodRunning, PodId: "a"}
	pending := v1.WorkloadPod{Phase: corev1.PodPending, PodId: "b"}
	// Running has higher phase priority than pending.
	assert.Assert(t, compareRayJobPodPriority(running, pending) > 0)
	assert.Assert(t, compareRayJobPodPriority(pending, running) < 0)

	// Same phase, tie broken by start time (later wins).
	now := time.Now().UTC()
	early := v1.WorkloadPod{Phase: corev1.PodRunning, PodId: "a", StartTime: timeutil.FormatRFC3339(now.Add(-time.Hour))}
	late := v1.WorkloadPod{Phase: corev1.PodRunning, PodId: "a", StartTime: timeutil.FormatRFC3339(now)}
	assert.Assert(t, compareRayJobPodPriority(late, early) > 0)

	// Same phase and time, tie broken by pod id.
	p1 := v1.WorkloadPod{Phase: corev1.PodRunning, PodId: "a"}
	p2 := v1.WorkloadPod{Phase: corev1.PodRunning, PodId: "b"}
	assert.Assert(t, compareRayJobPodPriority(p2, p1) > 0)
	assert.Equal(t, compareRayJobPodPriority(p1, p1), 0)
}

func TestUpdateWorkloadNodes(t *testing.T) {
	r := &SyncerReconciler{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "w",
		Labels: map[string]string{v1.WorkloadDispatchCntLabel: "1"},
	}}
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "p1", AdminNodeName: "n1", Rank: "0"},
		{PodId: "p2", AdminNodeName: "n2", Rank: "1"},
	}
	r.updateWorkloadNodes(w)
	assert.Equal(t, len(w.Status.Nodes), 1)
	assert.Equal(t, len(w.Status.Nodes[0]), 2)
}

func TestUpdateWorkloadNodesEmptyAtDispatchCountTwo(t *testing.T) {
	r := &SyncerReconciler{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "w",
		Labels: map[string]string{v1.WorkloadDispatchCntLabel: "2"},
	}}
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "p1", AdminNodeName: "n1", Rank: "0"},
	}
	r.updateWorkloadNodes(w)
	assert.Equal(t, len(w.Status.Nodes), 2)
	assert.Equal(t, len(w.Status.Nodes[0]), 0)
	assert.Equal(t, w.Status.Nodes[1][0], "n1")
}

func TestRemoveWorkloadPodEmptyId(t *testing.T) {
	r := &SyncerReconciler{}
	err := r.removeWorkloadPod(context.Background(), nil, &resourceMessage{})
	assert.NilError(t, err)
}

func TestIsStaleWorkloadGeneration(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{UID: "new-uid"}}
	assert.Equal(t, isStaleWorkloadGeneration(w, "old-uid"), true)
	assert.Equal(t, isStaleWorkloadGeneration(w, "new-uid"), false)
	assert.Equal(t, isStaleWorkloadGeneration(w, ""), false)
	assert.Equal(t, isStaleWorkloadGeneration(nil, "old-uid"), false)
}

func TestIsStaleWorkloadGenerationAcceptsAdoptedUid(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{UID: "admin-uid",
		Annotations: map[string]string{v1.WorkloadAdoptUidAnnotation: "local-uid"}}}
	assert.Equal(t, isStaleWorkloadGeneration(w, "local-uid"), false)
	assert.Equal(t, isStaleWorkloadGeneration(w, "admin-uid"), false)
	assert.Equal(t, isStaleWorkloadGeneration(w, "other-uid"), true)
}

func TestRemoveWorkloadPodIgnoresPreviousRun(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:              "w",
		UID:               "new-uid",
		CreationTimestamp: metav1.Now(),
		Annotations:       map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Status.Pods = []v1.WorkloadPod{{PodId: "p1", AdminNodeName: "n1", Phase: corev1.PodRunning}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).WithStatusSubresource(w).Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil, &resourceMessage{
		workloadId:  "w",
		name:        "p1",
		workloadUid: "old-uid",
	})
	assert.NilError(t, err)
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning)
}

func TestRemoveWorkloadPodNotFound(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil, &resourceMessage{workloadId: "missing", name: "p"})
	assert.NilError(t, err)
}

func TestRemoveWorkloadPodEnded(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadFailed
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil, &resourceMessage{workloadId: "w", name: "p"})
	assert.NilError(t, err)
}

func TestRemoveWorkloadPodNotInList(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.MaxRetry = 3
	w.Status.Pods = []v1.WorkloadPod{{PodId: "other"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w", name: "p", dispatchCount: 1})
	assert.NilError(t, err)
}

func TestRemoveWorkloadPodStopsLivePod(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.MaxRetry = 3
	w.Status.Pods = []v1.WorkloadPod{{PodId: "p1"}, {PodId: "p2"}}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w", name: "p1", dispatchCount: 1})
	assert.NilError(t, err)

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	// Non-application workload: the pod entry is kept and a still-live pod is
	// flipped to Stopped instead of being removed.
	assert.Equal(t, len(got.Status.Pods), 2)
	assert.Equal(t, got.Status.Pods[0].PodId, "p1")
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, got.Status.Pods[1].PodId, "p2")
}

// A runner set gets one ephemeral pod per CI job, so keeping a row per deleted
// pod grows without bound and every reconcile hydrates the whole list back from
// the DB. The job's detail lives in GitHub, so the row is dropped rather than
// kept as history.
func TestRemoveWorkloadPodDropsCICDEntry(t *testing.T) {
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind} {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
			Name:        "w",
			Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
		}}
		w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: kind}
		w.Spec.MaxRetry = 3
		w.Status.Pods = []v1.WorkloadPod{
			{PodId: "p1", Phase: corev1.PodRunning},
			{PodId: "p2", Phase: corev1.PodRunning},
		}
		cl := ctrlfake.NewClientBuilder().
			WithScheme(syncerScheme(t)).
			WithObjects(w).
			WithStatusSubresource(&v1.Workload{}).
			Build()
		r := &SyncerReconciler{Client: cl}
		err := r.removeWorkloadPod(context.Background(), nil,
			&resourceMessage{workloadId: "w", name: "p1", dispatchCount: 1})
		assert.NilError(t, err)

		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
		assert.Equal(t, len(got.Status.Pods), 1, kind)
		assert.Equal(t, got.Status.Pods[0].PodId, "p2", kind)
	}
}

func TestRemoveWorkloadPodStopsLivePodDuringTeardown(t *testing.T) {
	now := metav1.Now()
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:              "w",
		Annotations:       map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
		DeletionTimestamp: &now,
		Finalizers:        []string{"test/keep"},
	}}
	w.Spec.MaxRetry = 3
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "p1", Phase: corev1.PodRunning},
		{PodId: "p2", Phase: corev1.PodRunning},
	}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w", name: "p1", dispatchCount: 1})
	assert.NilError(t, err)

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	// Even while the workload is being torn down, the pod row is kept as history
	// and the still-live pod is recorded as Stopped rather than left at Running.
	assert.Equal(t, len(got.Status.Pods), 2)
	assert.Equal(t, got.Status.Pods[0].PodId, "p1")
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
}

func TestRemoveWorkloadPodKeepsHistoryOnTeardown(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Finalizers:  []string{"test/keep"},
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.MaxRetry = 3
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "p1", Phase: corev1.PodRunning},
		{PodId: "p2", Phase: corev1.PodFailed},
	}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	// The finalizer keeps the object around with a deletion timestamp set,
	// simulating workload teardown.
	assert.NilError(t, cl.Delete(context.Background(), w.DeepCopy()))

	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w", name: "p1", dispatchCount: 1})
	assert.NilError(t, err)

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	// History is preserved during teardown: both entries remain, the live pod is
	// flipped to Stopped, the already-terminal pod keeps its final phase.
	assert.Equal(t, len(got.Status.Pods), 2)
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, got.Status.Pods[1].Phase, corev1.PodFailed)
}

func TestRemoveWorkloadPodRepairsStaleAggregateAfterConflict(t *testing.T) {
	stored := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w",
		Annotations: map[string]string{
			v1.WorkloadDispatchedAnnotation:    "true",
			v1.WorkloadStatusOffloadAnnotation: v1.TrueStr,
		},
	}}
	stored.Status.NodeUsage = []v1.NodePodUsage{{
		Node: "n1", Active: map[string]int{"0": 1}, Running: map[string]int{"0": 1},
	}}
	cl, _ := storedWorkload(t, stored)

	ctrl := gomock.NewController(t)
	mockDB := mockclient.NewMockInterface(ctrl)
	mockDB.EXPECT().ListWorkloadPods(gomock.Any(), "w", gomock.Any()).Return([]*dbclient.WorkloadPod{
		dbclient.WorkloadPodFromV1("w", "", 1, &v1.WorkloadPod{
			PodId: "p1", AdminNodeName: "n1", Phase: corev1.PodPhase(v1.WorkloadStopped),
		}),
	}, nil)
	mockDB.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), "w", gomock.Any()).Return(nil, nil)

	viper.Reset()
	viper.Set("db.enable", true)
	t.Cleanup(viper.Reset)
	r := &SyncerReconciler{Client: cl, dbClient: mockDB}

	err := r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w", name: "p1"})
	assert.NilError(t, err)

	fresh := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, fresh))
	assert.Equal(t, len(fresh.Status.NodeUsage), 0)
	assert.Equal(t, len(fresh.Status.Pods), 0)
}

func TestRemoveWorkloadPodResolvesMeshWorkload(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Status.Pods = []v1.WorkloadPod{{
		PodId: "p1", AdminNodeName: "n1", Phase: corev1.PodRunning,
	}}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _, _ string) (*unstructured.Unstructured, error) {
			mesh := &unstructured.Unstructured{Object: map[string]interface{}{}}
			mesh.SetLabels(map[string]string{v1.WorkloadIdLabel: "w"})
			return mesh, nil
		})

	r := &SyncerReconciler{Client: cl}
	err := r.removeWorkloadPod(context.Background(), monkeyClientSets(),
		&resourceMessage{meshName: "mj-mesh-0", namespace: "ws", name: "p1"})
	assert.NilError(t, err)

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
}

func TestPersistMeshPodOwnership(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "mesh-worker-0",
		Namespace: "ws",
		Labels:    map[string]string{monarchMeshLabel: "mesh"},
	}}
	clientSet := k8sfake.NewSimpleClientset(pod)
	clientSets := &ClusterClientSets{
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(
			context.Background(), "cluster", clientSet),
	}
	r := &SyncerReconciler{}

	assert.NilError(t, r.persistMeshPodOwnership(context.Background(), clientSets, pod,
		"workload", "1", "1", "main"))

	got, err := clientSet.CoreV1().Pods("ws").Get(context.Background(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, v1.GetWorkloadId(got), "workload")
	assert.Equal(t, v1.GetGroupId(got), "1")
	resourceID, ok := v1.GetResourceId(got)
	assert.Assert(t, ok)
	assert.Equal(t, resourceID, 1)
	assert.Equal(t, v1.GetMainContainer(got), "main")
}

func TestHandleMonarchMeshDeleteReleasesOnlyItsGroup(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.Kind = common.MonarchJob
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "client", ResourceId: 0, GroupId: -1, AdminNodeName: "n1", Phase: corev1.PodRunning},
		{PodId: "mesh-1", ResourceId: 1, GroupId: 1, AdminNodeName: "n2", Phase: corev1.PodRunning},
		{PodId: "mesh-2", ResourceId: 1, GroupId: 2, AdminNodeName: "n3", Phase: corev1.PodRunning},
	}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _, _ string) (*unstructured.Unstructured, error) {
			mesh := &unstructured.Unstructured{Object: map[string]any{}}
			mesh.SetUID(apitypes.UID("old-mesh-uid"))
			mesh.SetFinalizers([]string{v1.MonarchMeshFinalizer})
			return mesh, nil
		})
	finalizerRemoved := false
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, _ []byte) error {
			finalizerRemoved = true
			return nil
		})

	r := &SyncerReconciler{Client: cl}
	result, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action:     ResourceDel,
			name:       "mesh",
			namespace:  "ws",
			uid:        apitypes.UID("old-mesh-uid"),
			workloadId: "w",
			groupId:    "1",
		})
	assert.NilError(t, err)
	assert.Equal(t, result.RequeueAfter, time.Duration(0))

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, got.Status.Pods[1].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, got.Status.Pods[2].Phase, corev1.PodRunning)
	assert.Equal(t, finalizerRemoved, true)
}

func TestHandleMonarchMeshDeleteSkipsSameNameReplacement(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _, _ string) (*unstructured.Unstructured, error) {
			mesh := &unstructured.Unstructured{Object: map[string]any{}}
			mesh.SetUID(apitypes.UID("new-mesh-uid"))
			return mesh, nil
		})

	r := &SyncerReconciler{}
	result, err := r.handleMonarchMesh(context.Background(), monkeyClientSets(), &resourceMessage{
		action: ResourceDel, name: "mesh", namespace: "ws", uid: apitypes.UID("old-mesh-uid"),
		workloadId: "old-workload", groupId: "1",
	})
	assert.NilError(t, err)
	assert.Equal(t, result.RequeueAfter, time.Duration(0))
}

func TestHandleMonarchMeshDeleteWaitsForPods(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _, _ string) (*unstructured.Unstructured, error) {
			return nil, apierrors.NewNotFound(
				schema.GroupResource{Group: "monarch.pytorch.org", Resource: "monarchmeshes"}, "mesh")
		})
	meshPod := podInCache("ws", "mesh-worker-0", "")
	meshPod.SetLabels(map[string]string{monarchMeshLabel: "mesh"})

	r := &SyncerReconciler{}
	result, err := r.handleMonarchMesh(context.Background(),
		clientSetsWithPodCache(t, true, meshPod), &resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.NilError(t, err)
	assert.Equal(t, result.RequeueAfter, time.Second)
}

func TestHandleMonarchMeshAddsFinalizerToExistingMesh(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _, _ string) (*unstructured.Unstructured, error) {
			return &unstructured.Unstructured{Object: map[string]any{}}, nil
		})
	finalizerAdded := false
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, _ []byte) error {
			finalizerAdded = true
			return nil
		})

	r := &SyncerReconciler{}
	_, err := r.handleMonarchMesh(context.Background(), monkeyClientSets(), &resourceMessage{
		action: ResourceAdd, name: "mesh", namespace: "ws",
	})
	assert.NilError(t, err)
	assert.Equal(t, finalizerAdded, true)
}

func TestHandleRaySubmitterTimeoutNonRayJob(t *testing.T) {
	r := &SyncerReconciler{}
	w := &v1.Workload{}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	ok, err := r.handleRaySubmitterTimeout(context.Background(), w, pod)
	assert.NilError(t, err)
	assert.Equal(t, ok, false)
}

// A pod event long after a RayJob succeeded must not turn it into a failure.
func TestHandleRaySubmitterTimeoutEndedWorkload(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.GroupVersionKind.Kind = common.RayJobKind
	w.Status.Phase = v1.WorkloadSucceeded
	end := time.Now().UTC().Add(-2 * MaxRayJobWaitTime * time.Second).Format(timeutil.TimeRFC3339Short)
	w.Status.Pods = []v1.WorkloadPod{{PodId: "submitter", EndTime: end}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).WithStatusSubresource(w).Build()
	r := &SyncerReconciler{Client: cl}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "submitter"}}
	ok, err := r.handleRaySubmitterTimeout(context.Background(), w, pod)
	assert.NilError(t, err)
	assert.Equal(t, ok, false)
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Phase, v1.WorkloadSucceeded)
}

func TestBuildPodTerminatedInfoRunningNoop(t *testing.T) {
	w := &v1.Workload{}
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, w, pod, wp, "main")
	// Running pod -> no termination info recorded.
	assert.Equal(t, wp.EndTime, "")
	assert.Equal(t, len(wp.Containers), 0)
}

func TestBuildPodTerminatedInfoFailed(t *testing.T) {
	w := &v1.Workload{}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase:   corev1.PodFailed,
		Reason:  "OOMKilled",
		Message: "out of memory",
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, w, pod, wp, "main")
	assert.Assert(t, wp.FailedMessage != "")
	assert.Assert(t, wp.EndTime != "")
}

func TestBuildPodTerminatedInfoSucceeded(t *testing.T) {
	w := &v1.Workload{}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodSucceeded,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
			},
		}},
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, w, pod, wp, "main")
	assert.Equal(t, len(wp.Containers), 1)
	assert.Assert(t, wp.EndTime != "")
}

// A container the kernel killed for memory is the case the pod-level reason
// cannot describe: status.reason carries the kill decisions made *above* the
// container (Evicted, Preempted, NodeLost) and is empty for an OOM, so consumers
// were left inferring it from exit code 137 -- which is any SIGKILL, and therefore
// also every eviction and every deliberate stop.
func TestBuildPodTerminatedInfoCarriesContainerReason(t *testing.T) {
	w := &v1.Workload{}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					Reason:   "OOMKilled",
					ExitCode: 137,
					Message:  "",
				},
			},
		}},
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, w, pod, wp, "main")
	assert.Equal(t, len(wp.Containers), 1)
	assert.Equal(t, wp.Containers[0].Reason, "OOMKilled")
	assert.Equal(t, wp.Containers[0].ExitCode, int32(137))
	// The pod-level field says nothing here, which is exactly why the container
	// one had to be carried.
	assert.Equal(t, wp.FailedMessage, "")
}

// The ordinary case still reports its reason, so a consumer can tell "the process
// exited badly" from "something killed it" without a second source.
func TestBuildPodTerminatedInfoCarriesOrdinaryReason(t *testing.T) {
	w := &v1.Workload{}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1},
			},
		}},
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, w, pod, wp, "main")
	assert.Equal(t, wp.Containers[0].Reason, "Error")
}

// A Post Training submitter whose log holds no result of its run keeps its termination message.
func TestBuildPodTerminatedInfoKeepsTheSubmitterMessageWithoutAResult(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w",
		Labels: map[string]string{v1.PostTrainingRunIdLabel: "pt-run-abc12"}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "w-sub", Namespace: "ws"}, Status: corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: common.RayJobSubmitterName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, Message: "submit failed"},
			},
		}},
	}}
	wp := &v1.WorkloadPod{}
	// The fake clientset serves "fake logs" for every pod: a log without any result line.
	buildPodTerminatedInfo(context.Background(), k8sfake.NewSimpleClientset(), w, pod, wp, "")
	assert.Equal(t, len(wp.Containers), 1)
	assert.Equal(t, wp.Containers[0].Message, "submit failed")
}

func TestGenerateStickyFault(t *testing.T) {
	// Empty node id -> nil fault, no error.
	f, err := generateStickyFault(&v1.Workload{}, "", syncerScheme(t))
	assert.NilError(t, err)
	assert.Assert(t, f == nil)

	// Valid node id -> a fault is generated.
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	f2, err := generateStickyFault(w, "node-1", syncerScheme(t))
	assert.NilError(t, err)
	assert.Assert(t, f2 != nil)
	assert.Equal(t, f2.Spec.Node.AdminName, "node-1")
}

// TestUpdateAdminWorkloadByPodPath patches the per-pod helpers so updateAdminWorkloadByPod
// runs its orchestration up to the "no update needed" early return.
func TestUpdateAdminWorkloadByPodPath(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getAdminWorkloadAndSyncPod",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ *corev1.Pod, _ *resourceMessage) (*v1.Workload, error) {
			return w, nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "handleRaySubmitterTimeout",
		func(_ *SyncerReconciler, _ context.Context, _ *v1.Workload, _ *corev1.Pod) (bool, error) {
			return false, nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getK8sNode",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ string) (*corev1.Node, error) {
			return &corev1.Node{}, nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "updateWorkloadNodeAndPods",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ *v1.Workload, _ *corev1.Pod, _ *corev1.Node) (v1.WorkloadPod, corev1.PodPhase, bool) {
			return v1.WorkloadPod{}, "", false
		})

	r := &SyncerReconciler{}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": "p1"},
		"status":   map[string]interface{}{"phase": "Running"},
	}}
	_, err := r.updateAdminWorkloadByPod(context.Background(), monkeyClientSets(), obj, &resourceMessage{workloadId: "w"})
	assert.NilError(t, err)
}

// TestHandlePodPath patches the informer lookup + per-pod update so handlePod runs the
// "object present" branch into updateAdminWorkloadByPod.
func TestHandlePodPath(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(&ClusterClientSets{}), "GetResourceInformer",
		func(_ *ClusterClientSets, _ context.Context, _ schema.GroupVersionKind) (informers.GenericInformer, error) {
			return nil, nil
		})
	patches.ApplyFunc(jobutils.GetObjectByInformer,
		func(informers.GenericInformer, string, string) (*unstructured.Unstructured, error) {
			return &unstructured.Unstructured{}, nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "updateAdminWorkloadByPod",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ *unstructured.Unstructured, _ *resourceMessage) (ctrlruntime.Result, error) {
			return ctrlruntime.Result{}, nil
		})

	r := &SyncerReconciler{}
	_, err := r.handlePod(context.Background(),
		&resourceMessage{name: "p1", namespace: "ns", gvk: schema.GroupVersionKind{Kind: "Pod"}},
		monkeyClientSets())
	assert.NilError(t, err)
}

func TestHandlePodIgnoresSameNameReplacement(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(&ClusterClientSets{}), "GetResourceInformer",
		func(_ *ClusterClientSets, _ context.Context, _ schema.GroupVersionKind) (informers.GenericInformer, error) {
			return nil, nil
		})
	patches.ApplyFunc(jobutils.GetObjectByInformer,
		func(informers.GenericInformer, string, string) (*unstructured.Unstructured, error) {
			obj := &unstructured.Unstructured{Object: map[string]any{}}
			obj.SetUID(apitypes.UID("new-pod-uid"))
			return obj, nil
		})
	called := false
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "updateAdminWorkloadByPod",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_ *unstructured.Unstructured, _ *resourceMessage) (ctrlruntime.Result, error) {
			called = true
			return ctrlruntime.Result{}, nil
		})

	r := &SyncerReconciler{}
	_, err := r.handlePod(context.Background(), &resourceMessage{
		name: "p1", namespace: "ns", uid: apitypes.UID("old-pod-uid"),
		gvk: schema.GroupVersionKind{Kind: "Pod"}, action: ResourceDel,
	}, monkeyClientSets())
	assert.NilError(t, err)
	assert.Equal(t, called, false)
}

// TestUpdateWorkloadNodeAndPodsAppend patches buildWorkloadPodInfo so the function
// appends a new pod entry and recomputes node assignments.
func TestUpdateWorkloadNodeAndPodsAppend(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "buildWorkloadPodInfo",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ *v1.Workload, _ *corev1.Pod, _ *corev1.Node) v1.WorkloadPod {
			return v1.WorkloadPod{PodId: "p1", AdminNodeName: "n1"}
		})

	r := &SyncerReconciler{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "w",
		Labels: map[string]string{v1.WorkloadDispatchCntLabel: "1"},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	podInfo, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, &corev1.Node{})
	assert.Equal(t, updated, true)
	assert.Equal(t, podInfo.PodId, "p1")
	assert.Equal(t, len(w.Status.Pods), 1)
}

// settledPodWorkload returns an offloaded workload whose hydrated pod already
// agrees with the live pod, plus the matching pod and node, so only the stored
// aggregate decides whether the sync has more work to do.
func settledPodWorkload(usage []v1.NodePodUsage) (*v1.Workload, *corev1.Pod, *corev1.Node) {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "w",
			Labels:      map[string]string{v1.WorkloadDispatchCntLabel: "1"},
			Annotations: map[string]string{v1.WorkloadStatusOffloadAnnotation: v1.TrueStr},
		},
		Status: v1.WorkloadStatus{
			NodeUsage: usage,
			Nodes:     [][]string{{"n1"}},
			Ranks:     [][]string{{"0"}},
			Pods: []v1.WorkloadPod{{
				PodId:         "p1",
				ResourceId:    0,
				AdminNodeName: "n1",
				Phase:         corev1.PodRunning,
				HostIp:        "10.0.0.1",
				StartTime:     "2026-09-02T07:50:51",
			}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, HostIP: "10.0.0.1",
			StartTime: &metav1.Time{Time: time.Date(2026, 9, 2, 7, 50, 51, 0, time.UTC)}},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{v1.NodeIdLabel: "n1"},
	}}
	return w, pod, node
}

// offloadedSyncer returns a reconciler configured the way the aggregate is
// actually maintained: DB enabled and a client present.
func offloadedSyncer(t *testing.T) *SyncerReconciler {
	t.Helper()
	viper.Reset()
	viper.Set("db.enable", true)
	t.Cleanup(viper.Reset)
	return &SyncerReconciler{dbClient: mockclient.NewMockInterface(gomock.NewController(t))}
}

// TestUpdateWorkloadNodeAndPodsSkipsUnchangedPod keeps the no-op path: a pod
// whose recorded phase, node, host IP and start time all still hold needs no
// status write. The aggregate is repaired on its own path, so it is not part of
// this decision.
func TestUpdateWorkloadNodeAndPodsSkipsUnchangedPod(t *testing.T) {
	w, pod, node := settledPodWorkload([]v1.NodePodUsage{{
		Node:    "n1",
		Active:  map[string]int{"0": 1},
		Running: map[string]int{"0": 1},
	}})

	r := offloadedSyncer(t)
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, node)
	assert.Equal(t, updated, false)
}

// TestUpdateWorkloadNodeAndPodsRefreshesEmptyDispatch covers a resumed
// workload: hydrate has an earlier dispatch but the current slot is missing.
// The pod looks unchanged; the current assignment still has to be rewritten.
func TestUpdateWorkloadNodeAndPodsRefreshesEmptyDispatch(t *testing.T) {
	w, pod, node := settledPodWorkload([]v1.NodePodUsage{{
		Node:    "n1",
		Active:  map[string]int{"0": 1},
		Running: map[string]int{"0": 1},
	}})
	w.Labels[v1.WorkloadDispatchCntLabel] = "2"
	w.Status.Nodes = [][]string{{"old-node"}}
	w.Status.Ranks = [][]string{{"0"}}

	r := offloadedSyncer(t)
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, node)
	assert.Equal(t, updated, true)
	assert.Equal(t, len(w.Status.Nodes), 2)
	assert.Equal(t, w.Status.Nodes[0][0], "old-node")
	assert.Equal(t, w.Status.Nodes[1][0], "n1")
}

// TestRepairNodeUsagePatchesAggregateOnly reproduces the placement lost to a
// patch race: the DB-hydrated pod names the node while the stored aggregate is
// still unscheduled. No later pod event differs either, so the repair is the
// only way out. It must write the aggregate without touching the DB, whose rows
// a worker handling a sibling pod owns; the mock client fails the test if any
// call reaches it.
func TestRepairNodeUsagePatchesAggregateOnly(t *testing.T) {
	w, _, _ := settledPodWorkload([]v1.NodePodUsage{{
		Node:   "",
		Active: map[string]int{"0": 1},
	}})
	// etcd carries the aggregate alone; the pod detail lives in the DB and
	// reaches the reconciler's copy through hydration.
	offloaded := w.DeepCopy()
	offloaded.Status.Pods = nil
	cl, stored := storedWorkload(t, offloaded)
	stored.Status = w.Status

	r := offloadedSyncer(t)
	r.Client = cl

	patched, err := r.repairNodeUsage(context.Background(), stored)
	assert.NilError(t, err)
	assert.Equal(t, patched, true)

	fresh := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, fresh))
	assert.Equal(t, len(fresh.Status.NodeUsage), 1)
	assert.Equal(t, fresh.Status.NodeUsage[0].Node, "n1")
	// The per-pod arrays stay out of etcd: the repair carries the aggregate alone.
	assert.Equal(t, len(fresh.Status.Pods), 0)
}

// TestRepairNodeUsageSkipsFreshAggregate keeps the no-op path: an aggregate that
// already matches the pod detail must not be rewritten on every resync of an
// unchanged pod.
func TestRepairNodeUsageSkipsFreshAggregate(t *testing.T) {
	w, _, _ := settledPodWorkload([]v1.NodePodUsage{{
		Node:    "n1",
		Active:  map[string]int{"0": 1},
		Running: map[string]int{"0": 1},
	}})

	patched, err := offloadedSyncer(t).repairNodeUsage(context.Background(), w)
	assert.NilError(t, err)
	assert.Equal(t, patched, false)
}

// TestIsNodeUsageStaleIgnoresNonOffloaded verifies workloads that still keep pod
// detail in etcd are untouched by the aggregate check.
func TestIsNodeUsageStaleIgnoresNonOffloaded(t *testing.T) {
	w, _, _ := settledPodWorkload(nil)
	w.Annotations = nil
	assert.Equal(t, offloadedSyncer(t).isNodeUsageStale(w), false)
}

// TestIsNodeUsageStaleIgnoresMissingDBClient covers the DB being enabled while
// the client failed to build: the aggregate is not maintained on that path
// either, so the check must stay off.
func TestIsNodeUsageStaleIgnoresMissingDBClient(t *testing.T) {
	viper.Reset()
	viper.Set("db.enable", true)
	defer viper.Reset()

	w, _, _ := settledPodWorkload(nil)

	r := &SyncerReconciler{}
	assert.Equal(t, r.isNodeUsageStale(w), false)
}

// TestGetAdminWorkloadAndSyncPodNonMesh covers the non-mesh path: the admin workload is
// fetched directly by message.workloadId and stamped with the dispatch count.
func TestGetAdminWorkloadAndSyncPodNonMesh(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).Build()
	r := &SyncerReconciler{Client: cl}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	got, err := r.getAdminWorkloadAndSyncPod(context.Background(), monkeyClientSets(), pod,
		&resourceMessage{workloadId: "w", dispatchCount: 2})
	assert.NilError(t, err)
	assert.Assert(t, got != nil)
	assert.Equal(t, v1.GetWorkloadDispatchCnt(got), 2)
}

// TestGetAdminWorkloadAndSyncPodMissingWorkload reproduces the nil-pointer panic:
// when the admin workload is deleted (NotFound), getAdminWorkload returns
// (nil, nil) and the sync must return (nil, nil) instead of dereferencing nil in
// SetLabel.
func TestGetAdminWorkloadAndSyncPodMissingWorkload(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).Build()
	r := &SyncerReconciler{Client: cl}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	got, err := r.getAdminWorkloadAndSyncPod(context.Background(), monkeyClientSets(), pod,
		&resourceMessage{workloadId: "missing", dispatchCount: 1})
	assert.NilError(t, err)
	assert.Assert(t, got == nil)
}

// TestBuildWorkloadPodInfo patches buildPodTerminatedInfo (the only clientSet user) so
// buildWorkloadPodInfo can assemble pod metadata without a live cluster.
func TestBuildWorkloadPodInfo(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(buildPodTerminatedInfo,
		func(context.Context, kubernetes.Interface, *v1.Workload, *corev1.Pod, *v1.WorkloadPod, string) {})

	r := &SyncerReconciler{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	pod.Status.HostIP = "1.2.3.4"
	info := r.buildWorkloadPodInfo(context.Background(), monkeyClientSets(), w, pod, &corev1.Node{})
	assert.Equal(t, info.PodId, "p1")
	assert.Equal(t, info.HostIp, "1.2.3.4")
}

// TestBuildWorkloadPodInfoVirtualKubeletNode verifies a provider virtual node without the
// SaFE node id label resolves to its own name, which is the admin Node name.
func TestBuildWorkloadPodInfoVirtualKubeletNode(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(buildPodTerminatedInfo,
		func(context.Context, kubernetes.Interface, *v1.Workload, *corev1.Pod, *v1.WorkloadPod, string) {})

	r := &SyncerReconciler{}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1"}}
	vk := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vk-1", Labels: map[string]string{
		v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue,
		v1.ExternalProviderLabel:      "spur",
	}}}
	assert.Equal(t, r.buildWorkloadPodInfo(context.Background(), monkeyClientSets(), w, pod, vk).AdminNodeName, "vk-1")

	thirdParty := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vk-2", Labels: map[string]string{
		v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue,
	}}}
	assert.Equal(t, r.buildWorkloadPodInfo(context.Background(), monkeyClientSets(), w, pod, thirdParty).AdminNodeName, "")

	managed := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "host-1", Labels: map[string]string{
		v1.NodeIdLabel: "admin-1",
	}}}
	assert.Equal(t, r.buildWorkloadPodInfo(context.Background(), monkeyClientSets(), w, pod, managed).AdminNodeName, "admin-1")
}

// TestGetMainContainerRank tests extraction of RANK environment variable
func TestGetMainContainerRank(t *testing.T) {
	tests := []struct {
		name         string
		workload     *v1.Workload
		pod          *corev1.Pod
		expectedRank string
	}{
		{
			name: "pod with RANK env variable",
			workload: &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1.MainContainerAnnotation: "main",
					},
				},
				Spec: v1.WorkloadSpec{
					Images: []string{"pytorch:latest"},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Env: []corev1.EnvVar{
								{Name: "RANK", Value: "0"},
								{Name: "WORLD_SIZE", Value: "4"},
							},
						},
					},
				},
			},
			expectedRank: "0",
		},
		{
			name: "pod with multiple containers",
			workload: &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1.MainContainerAnnotation: "worker",
					},
				},
				Spec: v1.WorkloadSpec{
					Images: []string{"pytorch:latest"},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "sidecar",
							Env: []corev1.EnvVar{
								{Name: "RANK", Value: "999"}, // Wrong container
							},
						},
						{
							Name: "worker",
							Env: []corev1.EnvVar{
								{Name: "RANK", Value: "2"},
							},
						},
					},
				},
			},
			expectedRank: "2",
		},
		{
			name: "pod without RANK env",
			workload: &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1.MainContainerAnnotation: "main",
					},
				},
				Spec: v1.WorkloadSpec{
					Images: []string{"pytorch:latest"},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Env: []corev1.EnvVar{
								{Name: "OTHER_VAR", Value: "value"},
							},
						},
					},
				},
			},
			expectedRank: "",
		},
		{
			name: "empty pod",
			workload: &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1.MainContainerAnnotation: "main",
					},
				},
				Spec: v1.WorkloadSpec{
					Images: []string{"pytorch:latest"},
				},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			expectedRank: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := getMainContainerName(tt.workload, tt.pod)
			rank := getMainContainerRank(name, tt.pod)
			tassert.Equal(t, tt.expectedRank, rank)
		})
	}
}

// TestCreateStickyNodeFaults tests the createStickyNodeFaults function
func TestCreateStickyNodeFaults(t *testing.T) {
	ctx := context.Background()
	scheme := setupTestScheme()

	t.Run("sticky nodes not enabled - should skip", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "1",
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)

		// Verify no fault was created
		faultList := &v1.FaultList{}
		err = cli.List(ctx, faultList)
		tassert.NoError(t, err)
		tassert.Empty(t, faultList.Items)
	})

	t.Run("dispatch count 2 with empty Nodes - must not panic", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "2",
				},
				Annotations: map[string]string{
					v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				},
			},
			Spec: v1.WorkloadSpec{MaxRetry: 3},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)
	})

	t.Run("missing history rebuilds current nodes and removes stale faults", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				UID:  "test-uid",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "2",
				},
				Annotations: map[string]string{
					v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				},
			},
			Spec: v1.WorkloadSpec{MaxRetry: 3},
			Status: v1.WorkloadStatus{
				Pods: []v1.WorkloadPod{{PodId: "p1", AdminNodeName: "new-node"}},
			},
		}
		stale := &v1.Fault{
			ObjectMeta: metav1.ObjectMeta{
				Name: commonfaults.GenerateFaultId("old-node", v1.StickyNodesMonitorId),
				Labels: map[string]string{
					v1.WorkloadIdLabel: workload.Name,
					v1.NodeIdLabel:     "old-node",
				},
			},
			Spec: v1.FaultSpec{MonitorId: v1.StickyNodesMonitorId},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)
		fault := &v1.Fault{}
		err = cli.Get(ctx, ctrlclient.ObjectKey{
			Name: commonfaults.GenerateFaultId("new-node", v1.StickyNodesMonitorId),
		}, fault)
		tassert.NoError(t, err)
		err = cli.Get(ctx, ctrlclient.ObjectKey{Name: stale.Name}, &v1.Fault{})
		tassert.True(t, apierrors.IsNotFound(err))
	})

	t.Run("count is zero - should skip", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "0",
				},
				Annotations: map[string]string{
					v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)

		// Verify no fault was created
		faultList := &v1.FaultList{}
		err = cli.List(ctx, faultList)
		tassert.NoError(t, err)
		tassert.Empty(t, faultList.Items)
	})

	t.Run("sticky nodes enabled with count=1 - should create faults", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				UID:  "test-uid",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "1",
				},
				Annotations: map[string]string{
					v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				},
			},
			Spec: v1.WorkloadSpec{
				MaxRetry: 3,
			},
			Status: v1.WorkloadStatus{
				Nodes: [][]string{
					{"node-1", "node-2"},
				},
				Pods: []v1.WorkloadPod{
					{AdminNodeName: "node-1"},
					{AdminNodeName: "node-2"},
				},
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)

		// Verify faults were created for both nodes
		faultList := &v1.FaultList{}
		err = cli.List(ctx, faultList)
		tassert.NoError(t, err)
		tassert.Len(t, faultList.Items, 2)

		// Verify fault IDs
		faultIds := make(map[string]bool)
		for _, f := range faultList.Items {
			faultIds[f.Name] = true
		}
		expectedFault1 := commonfaults.GenerateFaultId("node-1", v1.StickyNodesMonitorId)
		expectedFault2 := commonfaults.GenerateFaultId("node-2", v1.StickyNodesMonitorId)
		tassert.True(t, faultIds[expectedFault1], "fault for node-1 should exist")
		tassert.True(t, faultIds[expectedFault2], "fault for node-2 should exist")
	})

	t.Run("sticky nodes enabled with count=2 - should add new and delete old faults", func(t *testing.T) {
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-workload",
				UID:  "test-uid",
				Labels: map[string]string{
					v1.WorkloadDispatchCntLabel: "2",
				},
				Annotations: map[string]string{
					v1.RetryOnOriginalNodesAnnotation: v1.TrueStr,
				},
			},
			Spec: v1.WorkloadSpec{
				MaxRetry: 3,
			},
			Status: v1.WorkloadStatus{
				Nodes: [][]string{
					{"node-1", "node-2"}, // previous nodes
					{"node-2", "node-3"}, // current nodes (node-1 removed, node-3 added)
				},
				Pods: []v1.WorkloadPod{
					{AdminNodeName: "node-2"},
					{AdminNodeName: "node-3"},
				},
			},
		}

		// Pre-create fault for node-1 (which should be deleted)
		existingFault := &v1.Fault{
			ObjectMeta: metav1.ObjectMeta{
				Name: commonfaults.GenerateFaultId("node-1", v1.StickyNodesMonitorId),
			},
			Spec: v1.FaultSpec{
				MonitorId: v1.StickyNodesMonitorId,
			},
		}
		cli := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(existingFault).Build()
		r := &SyncerReconciler{Client: cli}

		err := r.createStickyNodeFaults(ctx, workload)
		tassert.NoError(t, err)

		// Verify fault for node-3 was created
		expectedFault3 := commonfaults.GenerateFaultId("node-3", v1.StickyNodesMonitorId)
		fault3 := &v1.Fault{}
		err = cli.Get(ctx, ctrlclient.ObjectKey{Name: expectedFault3}, fault3)
		tassert.NoError(t, err, "fault for node-3 should be created")

		// Verify fault for node-1 was deleted
		expectedFault1 := commonfaults.GenerateFaultId("node-1", v1.StickyNodesMonitorId)
		fault1 := &v1.Fault{}
		err = cli.Get(ctx, ctrlclient.ObjectKey{Name: expectedFault1}, fault1)
		tassert.True(t, apierrors.IsNotFound(err), "fault for node-1 should be deleted")
	})
}

// TestSortWorkloadPods tests sorting of workload pods by IP and ID
func TestSortWorkloadPods(t *testing.T) {
	tests := []struct {
		name          string
		inputPods     []v1.WorkloadPod
		expectedOrder []string // Pod IDs in expected order
	}{
		{
			name: "sort by different IPs",
			inputPods: []v1.WorkloadPod{
				{PodId: "pod-1", HostIp: "192.168.1.1"},
				{PodId: "pod-2", HostIp: "192.168.1.100"},
				{PodId: "pod-3", HostIp: "192.168.1.50"},
			},
			expectedOrder: []string{"pod-1", "pod-3", "pod-2"}, // Sorted by IP descending
		},
		{
			name: "sort by pod ID when same IP",
			inputPods: []v1.WorkloadPod{
				{PodId: "pod-c", HostIp: "192.168.1.1"},
				{PodId: "pod-a", HostIp: "192.168.1.1"},
				{PodId: "pod-b", HostIp: "192.168.1.1"},
			},
			expectedOrder: []string{"pod-a", "pod-b", "pod-c"}, // Sorted by pod ID ascending
		},
		{
			name: "mixed IPs and IDs",
			inputPods: []v1.WorkloadPod{
				{PodId: "pod-2", HostIp: "10.0.0.5"},
				{PodId: "pod-1", HostIp: "10.0.0.5"},
				{PodId: "pod-4", HostIp: "10.0.0.10"},
				{PodId: "pod-3", HostIp: "10.0.0.10"},
			},
			expectedOrder: []string{"pod-1", "pod-2", "pod-3", "pod-4"},
		},
		{
			name: "single pod",
			inputPods: []v1.WorkloadPod{
				{PodId: "pod-1", HostIp: "192.168.1.1"},
			},
			expectedOrder: []string{"pod-1"},
		},
		{
			name:          "empty pods",
			inputPods:     []v1.WorkloadPod{},
			expectedOrder: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := &v1.Workload{
				Spec: v1.WorkloadSpec{
					GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
				},
				Status: v1.WorkloadStatus{
					Pods: tt.inputPods,
				},
			}

			sortWorkloadPods(workload)

			tassert.Equal(t, len(tt.expectedOrder), len(workload.Status.Pods))
			for i, expectedPodId := range tt.expectedOrder {
				tassert.Equal(t, expectedPodId, workload.Status.Pods[i].PodId,
					"Pod at index %d should be %s", i, expectedPodId)
			}
		})
	}
}

// TestSortWorkloadPodsRayJob tests RayJob pod sorting: submitter first, then head, then worker by name
func TestSortWorkloadPodsRayJob(t *testing.T) {
	inputPods := []v1.WorkloadPod{
		{PodId: "rdma-bench-sleep-fwlts-rfz2g-1-worker-jddbx"},
		{PodId: "rdma-bench-sleep-fwlts-rfz2g-head-4cbqm"},
		{PodId: "rdma-bench-sleep-fwlts-zqndk"},
		{PodId: "rdma-bench-sleep-fwlts-rfz2g-2-worker-jddbx"},
	}
	expectedOrder := []string{
		"rdma-bench-sleep-fwlts-zqndk",                // submitter (no -head-/-worker-)
		"rdma-bench-sleep-fwlts-rfz2g-head-4cbqm",     // head
		"rdma-bench-sleep-fwlts-rfz2g-1-worker-jddbx", // worker 1
		"rdma-bench-sleep-fwlts-rfz2g-2-worker-jddbx", // worker 2
	}

	workload := &v1.Workload{
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.RayJobKind},
		},
		Status: v1.WorkloadStatus{
			Pods: inputPods,
		},
	}

	sortWorkloadPods(workload)

	tassert.Equal(t, len(expectedOrder), len(workload.Status.Pods))
	for i, expectedPodId := range expectedOrder {
		tassert.Equal(t, expectedPodId, workload.Status.Pods[i].PodId,
			"Pod at index %d should be %s", i, expectedPodId)
	}
}

// TestGetRayJobPodSlotKey tests RayJob pod slot key extraction
func TestGetRayJobPodSlotKey(t *testing.T) {
	tests := []struct {
		podId    string
		expected string
	}{
		{"rdma-bench-sleep-fwlts-zqndk", "submitter"},
		{"rdma-bench-sleep-fwlts-rfz2g-head-4cbqm", "head"},
		// Each worker pod owns its slot (full pod name) so concurrent replicas
		// in the same worker group are never collapsed into one slot.
		{"rdma-bench-sleep-fwlts-rfz2g-1-worker-jddbx", "rdma-bench-sleep-fwlts-rfz2g-1-worker-jddbx"},
		{"rdma-bench-sleep-fwlts-rfz2g-1-worker-abcde", "rdma-bench-sleep-fwlts-rfz2g-1-worker-abcde"},
		{"rdma-bench-sleep-fwlts-rfz2g-2-worker-jddbx", "rdma-bench-sleep-fwlts-rfz2g-2-worker-jddbx"},
	}
	for _, tt := range tests {
		t.Run(tt.podId, func(t *testing.T) {
			tassert.Equal(t, tt.expected, getRayJobPodSlotKey(tt.podId))
		})
	}
}

// TestPruneStaleRayJobPods tests removal of historical RayJob pods after restart
func TestPruneStaleRayJobPods(t *testing.T) {
	tests := []struct {
		name           string
		inputPods      []v1.WorkloadPod
		expectedPodIds []string
	}{
		{
			name: "keep running head over failed head",
			inputPods: []v1.WorkloadPod{
				{PodId: "job-rfz2g-head-old123", Phase: corev1.PodFailed, StartTime: "2025-01-01T00:00:00Z"},
				{PodId: "job-rfz2g-head-new456", Phase: corev1.PodRunning, StartTime: "2025-01-01T01:00:00Z"},
				{PodId: "job-submitter", Phase: corev1.PodRunning},
			},
			expectedPodIds: []string{"job-rfz2g-head-new456", "job-submitter"},
		},
		{
			// Worker pods each own their slot, so distinct workers are never
			// collapsed (even those sharing the same worker-group index).
			name: "keep all distinct workers, dedup only head",
			inputPods: []v1.WorkloadPod{
				{PodId: "job-rfz2g-head-old123", Phase: corev1.PodFailed, StartTime: "2025-01-01T00:00:00Z"},
				{PodId: "job-rfz2g-head-new456", Phase: corev1.PodRunning, StartTime: "2025-01-01T01:00:00Z"},
				{PodId: "job-rfz2g-1-worker-aaa", Phase: corev1.PodRunning},
				{PodId: "job-rfz2g-1-worker-bbb", Phase: corev1.PodRunning},
				{PodId: "job-rfz2g-2-worker-abc", Phase: corev1.PodRunning},
			},
			expectedPodIds: []string{
				"job-rfz2g-head-new456",
				"job-rfz2g-1-worker-aaa",
				"job-rfz2g-1-worker-bbb",
				"job-rfz2g-2-worker-abc",
			},
		},
		{
			// Regression for #590: a single worker group with many replicas
			// (all named "<cluster>-1-worker-<random>") must keep every pod.
			name: "multi-replica worker group keeps all replicas",
			inputPods: []v1.WorkloadPod{
				{PodId: "miles-9node-fn4lb-2964j-head-8dx95", Phase: corev1.PodRunning},
				{PodId: "miles-9node-fn4lb-2964j-1-worker-2kfz5", Phase: corev1.PodRunning},
				{PodId: "miles-9node-fn4lb-2964j-1-worker-2q4dq", Phase: corev1.PodRunning},
				{PodId: "miles-9node-fn4lb-2964j-1-worker-b9f2m", Phase: corev1.PodRunning},
				{PodId: "miles-9node-fn4lb-2964j-1-worker-bvspp", Phase: corev1.PodRunning},
				{PodId: "miles-9node-fn4lb-wd9sd", Phase: corev1.PodRunning},
			},
			expectedPodIds: []string{
				"miles-9node-fn4lb-2964j-head-8dx95",
				"miles-9node-fn4lb-2964j-1-worker-2kfz5",
				"miles-9node-fn4lb-2964j-1-worker-2q4dq",
				"miles-9node-fn4lb-2964j-1-worker-b9f2m",
				"miles-9node-fn4lb-2964j-1-worker-bvspp",
				"miles-9node-fn4lb-wd9sd",
			},
		},
		{
			name: "no pruning when each slot has one pod",
			inputPods: []v1.WorkloadPod{
				{PodId: "job-submitter", Phase: corev1.PodRunning},
				{PodId: "job-rfz2g-head-abc", Phase: corev1.PodRunning},
				{PodId: "job-rfz2g-1-worker-abc", Phase: corev1.PodRunning},
			},
			expectedPodIds: []string{"job-submitter", "job-rfz2g-head-abc", "job-rfz2g-1-worker-abc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := pruneStaleRayJobPods(tt.inputPods)
			tassert.Equal(t, len(tt.expectedPodIds), len(result))
			resultIds := make(map[string]bool)
			for _, pod := range result {
				resultIds[pod.PodId] = true
			}
			for _, expectedId := range tt.expectedPodIds {
				tassert.True(t, resultIds[expectedId], "expected pod %s to be kept", expectedId)
			}
		})
	}
}

// podRecord builds a pod record started `age` ago, or with no start time at all
// when age is zero, which is what a pod that never ran leaves behind.
func podRecord(podId, node string, phase corev1.PodPhase, age time.Duration) v1.WorkloadPod {
	p := v1.WorkloadPod{PodId: podId, AdminNodeName: node, Phase: phase}
	if age > 0 {
		p.StartTime = timeutil.FormatRFC3339(time.Now().UTC().Add(-age))
	}
	return p
}

func dispatchedWorkloadWithPods(name string, dispatchedAgo time.Duration, pods ...v1.WorkloadPod) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: name}}
	w.Spec.Workspace = "ws"
	// Matches newTestClientSets: the cache read refuses a workload from elsewhere.
	v1.SetLabel(w, v1.ClusterIdLabel, "c1")
	v1.SetAnnotation(w, v1.WorkloadDispatchedAnnotation,
		timeutil.FormatRFC3339(time.Now().UTC().Add(-dispatchedAgo)))
	w.Status.Pods = pods
	return w
}

// storedWorkload puts the workload behind a fake client and hands back the stored
// copy. The status patch is resourceVersion-guarded, so a hand-built object would
// conflict rather than write.
func storedWorkload(t *testing.T, w *v1.Workload) (ctrlclient.Client, *v1.Workload) {
	t.Helper()
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w.DeepCopy()).
		WithStatusSubresource(&v1.Workload{}).
		Build()
	stored := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: w.Name}, stored))
	return cl, stored
}

// A record left at Running because its delete event was lost keeps charging the
// workspace, so it is what the reconcile has to find.
func TestVanishedPodIdsReleasesRecordsWithoutAPod(t *testing.T) {
	w := dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
		podRecord("alive", "n1", corev1.PodRunning, time.Hour),
	)

	gone := vanishedPodIds(w, map[string]struct{}{"alive": {}})

	assert.Equal(t, len(gone), 1)
	assert.Equal(t, gone[0], "gone")
}

func TestVanishedPodIdsLeavesRecordsItCannotJudge(t *testing.T) {
	w := dispatchedWorkloadWithPods("w", time.Hour,
		// Already terminal: costs nothing and keeps its final phase.
		podRecord("succeeded", "n1", corev1.PodSucceeded, time.Hour),
		podRecord("stopped", "n1", corev1.PodPhase(v1.WorkloadStopped), time.Hour),
		// Started inside the grace period: a pod this new may belong to another
		// process that has seen it while this cache has not.
		podRecord("fresh", "n1", corev1.PodRunning, time.Second),
	)

	assert.Equal(t, len(vanishedPodIds(w, map[string]struct{}{})), 0)
}

// A pod that never ran has no start time, so its age can only be inferred from
// the workload's dispatch.
func TestVanishedPodIdsJudgesStartlessRecordsByDispatch(t *testing.T) {
	pending := podRecord("pending", "", corev1.PodPending, 0)

	old := dispatchedWorkloadWithPods("w", time.Hour, pending)
	gone := vanishedPodIds(old, map[string]struct{}{})
	assert.Equal(t, len(gone), 1)
	assert.Equal(t, gone[0], "pending")

	// Dispatched moments ago: the pod may simply not be scheduled yet.
	fresh := dispatchedWorkloadWithPods("w", time.Second, pending)
	assert.Equal(t, len(vanishedPodIds(fresh, map[string]struct{}{})), 0)
}

// livePodsStub is the answer a patched livePodNames gives, plus how many times it
// was asked. Both answers may be changed between calls, which is how a test drives
// a failed comparison followed by a successful one.
type livePodsStub struct {
	live  map[string]struct{}
	ok    bool
	calls int
}

// patchLivePods replaces the informer read so the reconcile's own decisions can be
// tested without informer machinery. The read itself is covered by
// TestLivePodNames* below, which exercises the real one against a real cache.
func patchLivePods(patches *gomonkey.Patches, stub *livePodsStub) {
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "livePodNames",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_ *v1.Workload) (map[string]struct{}, bool) {
			stub.calls++
			return stub.live, stub.ok
		})
}

// fakeSharedIndexInformer answers HasSynced and nothing else, which is all
// livePodNames asks of the informer.
type fakeSharedIndexInformer struct {
	cache.SharedIndexInformer
	synced bool
}

func (f *fakeSharedIndexInformer) HasSynced() bool { return f.synced }

type fakeGenericInformer struct {
	informer cache.SharedIndexInformer
	lister   cache.GenericLister
}

func (f fakeGenericInformer) Informer() cache.SharedIndexInformer { return f.informer }
func (f fakeGenericInformer) Lister() cache.GenericLister         { return f.lister }

// podInCache builds the unstructured pod a dynamic informer would hold.
func podInCache(namespace, name, workloadId string) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Pod"}}
	pod.SetNamespace(namespace)
	pod.SetName(name)
	if workloadId != "" {
		pod.SetLabels(map[string]string{v1.WorkloadIdLabel: workloadId})
	}
	return pod
}

// clientSetsWithPodCache registers a pod informer whose cache holds the given pods.
func clientSetsWithPodCache(t *testing.T, synced bool, pods ...*unstructured.Unstructured) *ClusterClientSets {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, p := range pods {
		assert.NilError(t, indexer.Add(p))
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cs := newTestClientSets()
	assert.NilError(t, cs.resourceInformers.Add(podResourceGVK.String(), &resourceInformer{
		GenericInformer: fakeGenericInformer{
			informer: &fakeSharedIndexInformer{synced: synced},
			lister:   cache.NewGenericLister(indexer, schema.GroupResource{Resource: "pods"}),
		},
		context: ctx,
		cancel:  cancel,
	}))
	return cs
}

// A runner set owns its runners in the workspace and the ARC listener in the
// controller's namespace, and both have pod records. Scoping the cache read to the
// workspace reported the listener as vanished and released a record for a pod that
// was running.
func TestLivePodNamesSeesPodsInAnyNamespace(t *testing.T) {
	w := dispatchedWorkloadWithPods("rs", time.Hour)
	clientSets := clientSetsWithPodCache(t, true,
		podInCache("ws", "rs-runner-1", "rs"),
		podInCache("arc-systems", "rs-b9bccbd6-listener", "rs"),
		podInCache("ws", "other-master-0", "other"),
	)
	r := &SyncerReconciler{}

	live, ok := r.livePodNames(context.Background(), clientSets, w)

	assert.Equal(t, ok, true)
	assert.Equal(t, len(live), 2)
	_, hasRunner := live["rs-runner-1"]
	assert.Equal(t, hasRunner, true)
	_, hasListener := live["rs-b9bccbd6-listener"]
	assert.Equal(t, hasListener, true, "the listener runs outside the workspace and still counts")
	_, hasOther := live["other-master-0"]
	assert.Equal(t, hasOther, false, "another workload's pod is not this one's")
}

// A Monarch mesh pod carries neither SaFE label -- MonarchMesh exposes a bare PodSpec
// with no metadata to stamp -- while its record is attributed through the mesh object.
// Deciding existence by label alone would report a running mesh as vanished and
// release every one of its records.
func TestLivePodNamesResolvesMonarchMeshPods(t *testing.T) {
	w := dispatchedWorkloadWithPods("mj", time.Hour,
		podRecord("mj-client-0", "n1", corev1.PodRunning, time.Hour),
		podRecord("mj-mesh-0-worker-0", "n1", corev1.PodRunning, time.Hour))
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.MonarchJob}

	meshPod := podInCache("ws", "mj-mesh-0-worker-0", "")
	meshPod.SetLabels(map[string]string{monarchMeshLabel: "mj-mesh-0"})
	otherMeshPod := podInCache("ws", "other-mesh-0-worker-0", "")
	otherMeshPod.SetLabels(map[string]string{monarchMeshLabel: "other-mesh-0"})
	clientSets := clientSetsWithPodCache(t, true,
		podInCache("ws", "mj-client-0", "mj"), meshPod, otherMeshPod)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	meshLookups := 0
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			name, namespace string) (*unstructured.Unstructured, error) {
			meshLookups++
			owner := "mj"
			if name != "mj-mesh-0" {
				owner = "another-monarch-job"
			}
			mesh := podInCache(namespace, name, owner)
			return mesh, nil
		})

	r := &SyncerReconciler{}
	live, ok := r.livePodNames(context.Background(), clientSets, w)

	assert.Equal(t, ok, true)
	assert.Equal(t, len(live), 2)
	_, hasClient := live["mj-client-0"]
	assert.Equal(t, hasClient, true, "the client pod is labelled and found directly")
	_, hasMesh := live["mj-mesh-0-worker-0"]
	assert.Equal(t, hasMesh, true, "the mesh pod is found through its mesh object")
	_, hasOther := live["other-mesh-0-worker-0"]
	assert.Equal(t, hasOther, false, "another job's mesh is not this one's")
	assert.Equal(t, meshLookups, 1,
		"only a mesh named by a record is resolved, once, not once per pod")
}

// Mesh teardown is routine, and an unrelated job's is not this workload's problem:
// no record names those pods, so the mesh is never read and cannot make the answer
// unknown.
func TestLivePodNamesIgnoresAStrangerMeshItCannotRead(t *testing.T) {
	w := dispatchedWorkloadWithPods("mj", time.Hour,
		podRecord("mj-client-0", "n1", corev1.PodRunning, time.Hour))
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.MonarchJob}

	strangerPod := podInCache("ws", "other-mesh-0-worker-0", "")
	strangerPod.SetLabels(map[string]string{monarchMeshLabel: "other-mesh-0"})
	clientSets := clientSetsWithPodCache(t, true,
		podInCache("ws", "mj-client-0", "mj"), strangerPod)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	meshLookups := 0
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_, _ string) (*unstructured.Unstructured, error) {
			meshLookups++
			return nil, errors.New("mesh being torn down")
		})

	r := &SyncerReconciler{}
	live, ok := r.livePodNames(context.Background(), clientSets, w)

	assert.Equal(t, ok, true)
	assert.Equal(t, meshLookups, 0, "a pod no record names is never resolved")
	_, hasClient := live["mj-client-0"]
	assert.Equal(t, hasClient, true)
}

// A mesh that cannot be read may be this workload's own, so the answer is unknown
// rather than "those pods are gone".
func TestLivePodNamesRefusesWhenAMeshCannotBeRead(t *testing.T) {
	w := dispatchedWorkloadWithPods("mj", time.Hour,
		podRecord("mj-mesh-0-worker-0", "n1", corev1.PodRunning, time.Hour))
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.MonarchJob}
	meshPod := podInCache("ws", "mj-mesh-0-worker-0", "")
	meshPod.SetLabels(map[string]string{monarchMeshLabel: "mj-mesh-0"})
	clientSets := clientSetsWithPodCache(t, true, meshPod)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_, _ string) (*unstructured.Unstructured, error) {
			return nil, errors.New("mesh unreachable")
		})

	r := &SyncerReconciler{}
	live, ok := r.livePodNames(context.Background(), clientSets, w)

	assert.Equal(t, ok, false)
	assert.Equal(t, len(live), 0)
}

// "Not found out" and "none exist" are the same bytes out of an unsynced cache, so
// the two must not be the same answer.
func TestLivePodNamesReportsWhatItCouldNotEstablish(t *testing.T) {
	w := dispatchedWorkloadWithPods("rs", time.Hour)
	r := &SyncerReconciler{}

	// A cache that holds the pods but has not synced: acting on it would stop
	// every record of every workload.
	unsynced := clientSetsWithPodCache(t, false, podInCache("ws", "rs-runner-1", "rs"))
	live, ok := r.livePodNames(context.Background(), unsynced, w)
	assert.Equal(t, ok, false)
	assert.Equal(t, len(live), 0)

	// No pod informer on this cluster at all.
	live, ok = r.livePodNames(context.Background(), newTestClientSets(), w)
	assert.Equal(t, ok, false)
	assert.Equal(t, len(live), 0)

	live, ok = r.livePodNames(context.Background(), nil, w)
	assert.Equal(t, ok, false)
	assert.Equal(t, len(live), 0)
}

func TestReconcileVanishedPodsStopsThemAndRunsOnce(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone1", "n1", corev1.PodRunning, time.Hour),
		podRecord("alive", "n1", corev1.PodRunning, time.Hour),
		podRecord("gone2", "n2", corev1.PodRunning, time.Hour),
	))
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{live: map[string]struct{}{"alive": {}}, ok: true}
	patchLivePods(patches, stub)

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	// History is kept for this kind, so the records stay and stop counting by phase
	// rather than by being removed.
	assert.Equal(t, len(got.Status.Pods), 3)
	byId := map[string]corev1.PodPhase{}
	for _, p := range got.Status.Pods {
		byId[p.PodId] = p.Phase
	}
	assert.Equal(t, byId["gone1"], corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, byId["gone2"], corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, byId["alive"], corev1.PodRunning)

	// The drift this repairs is opened by a process ending, so a second event for
	// the same workload must not pay for the comparison again.
	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))
	assert.Equal(t, stub.calls, 1)
}

// The re-read yields no workload when it was deleted between the event and this
// pass, and none either when the Get fails. Both reach the same exit, which must not
// dereference it -- a panic there is not contained and ends the process.
func TestReconcileVanishedPodsSurvivesAVanishedWorkload(t *testing.T) {
	w := dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour))
	// The client holds no workload, so the re-read is a not-found the Get swallows.
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w,
		&resourceMessage{action: ResourceAdd}))

	// Re-armed rather than remembered: nothing was compared, so a later event for a
	// workload that comes back still gets its pass.
	_, remembered := r.vanishedPodsChecked.Load("w")
	assert.Equal(t, remembered, false)
}

func TestReconcileVanishedPodsDropsCICDRecords(t *testing.T) {
	rs := dispatchedWorkloadWithPods("rs", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
		podRecord("alive", "n1", corev1.PodRunning, time.Hour),
	)
	rs.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.CICDScaleRunnerSetKind}
	cl, w := storedWorkload(t, rs)
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchLivePods(patches, &livePodsStub{live: map[string]struct{}{"alive": {}}, ok: true})

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "rs"}, got))
	// A CI runner keeps no history, so the record goes rather than being kept as a
	// stopped row -- the same policy the delete-event path applies.
	assert.Equal(t, len(got.Status.Pods), 1)
	assert.Equal(t, got.Status.Pods[0].PodId, "alive")
}

// Records left over from a round that is being re-scheduled must not be judged:
// reSchedule drops the dispatch annotation, and without it there is no clock to
// measure a record against.
func TestReconcileVanishedPodsSkipsUndispatchedWorkloads(t *testing.T) {
	undispatched := dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
	)
	v1.RemoveAnnotation(undispatched, v1.WorkloadDispatchedAnnotation)
	cl, w := storedWorkload(t, undispatched)
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{live: map[string]struct{}{}, ok: true}
	patchLivePods(patches, stub)

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))

	assert.Equal(t, stub.calls, 0, "nothing is compared before the workload is dispatched")
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, len(got.Status.Pods), 1)
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning)
}

// The event that triggers this may have written the status through a deep copy,
// leaving the caller's pointer a version behind. The pass re-reads, so the release
// still lands instead of writing the database from a stale list and then having the
// guarded etcd patch rejected.
func TestReconcileVanishedPodsWorksFromAStaleCaller(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
	))
	// Something else writes the workload, so the stored version moves past this copy.
	bumped := w.DeepCopy()
	v1.SetLabel(bumped, "test/bumped", v1.TrueStr)
	assert.NilError(t, cl.Update(context.Background(), bumped))

	r := &SyncerReconciler{Client: cl}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{live: map[string]struct{}{}, ok: true}
	patchLivePods(patches, stub)

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w,
		&resourceMessage{action: ResourceAdd}))

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
}

// A write that fails for any other reason must not spend the workload's one pass.
func TestReconcileVanishedPodsReleasesTheEntryOnAWriteFailure(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
	))
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchLivePods(patches, &livePodsStub{live: map[string]struct{}{}, ok: true})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "patchWorkloadPodStatus",
		func(_ *SyncerReconciler, _ context.Context, _ *v1.Workload, _ map[string]any) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, "w", errors.New("stale"))
		})

	err := r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w,
		&resourceMessage{action: ResourceAdd})

	assert.Assert(t, err != nil)
	assert.Equal(t, apierrors.IsConflict(err), true)
	_, remembered := r.vanishedPodsChecked.Load("w")
	assert.Equal(t, remembered, false, "a failed write must not spend the one pass")

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning, "nothing is half-written")
}

func TestIndexOfPod(t *testing.T) {
	pods := []v1.WorkloadPod{{PodId: "a"}, {PodId: "b"}}
	assert.Equal(t, indexOfPod(pods, "a"), 0)
	assert.Equal(t, indexOfPod(pods, "b"), 1)
	assert.Equal(t, indexOfPod(pods, "missing"), -1)
	assert.Equal(t, indexOfPod(nil, "a"), -1)
}

// Teardown deletes pods on purpose, so it is not evidence that records should be
// released -- and it must not spend the one pass the workload gets, since a
// re-schedule tears the old objects down the same way before dispatching again.
func TestReconcileVanishedPodsSkipsTeardown(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
	))
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{live: map[string]struct{}{}, ok: true}
	patchLivePods(patches, stub)

	for _, action := range []string{ResourceDel, ResourceDeleting} {
		assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w,
			&resourceMessage{action: action}))
		assert.Equal(t, stub.calls, 0, action)
		_, remembered := r.vanishedPodsChecked.Load("w")
		assert.Equal(t, remembered, false, action)
	}

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning)
}

// An ended workload costs no quota, so there is nothing to reconcile -- and
// forgetting it is what keeps the memo to the live set instead of growing by one
// entry per CI job for the life of the process.
func TestReconcileVanishedPodsForgetsEndedWorkloads(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("gone", "n1", corev1.PodRunning, time.Hour),
	))
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{live: map[string]struct{}{}, ok: true}
	patchLivePods(patches, stub)

	// First pass while it runs: the record is released and the workload remembered.
	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))
	assert.Equal(t, stub.calls, 1)
	_, remembered := r.vanishedPodsChecked.Load("w")
	assert.Equal(t, remembered, true)

	w.Status.Phase = v1.WorkloadSucceeded
	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))
	assert.Equal(t, stub.calls, 1, "an ended workload is not compared again")
	_, remembered = r.vanishedPodsChecked.Load("w")
	assert.Equal(t, remembered, false, "the entry is dropped once the workload ends")
}

// The one way this could destroy live state: an unsynced cache answers "no pods"
// and every record is stopped. Not knowing has to mean not acting, and the next
// event has to try again.
func TestReconcileVanishedPodsDoesNothingWhenNothingIsKnown(t *testing.T) {
	cl, w := storedWorkload(t, dispatchedWorkloadWithPods("w", time.Hour,
		podRecord("p1", "n1", corev1.PodRunning, time.Hour),
	))
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	stub := &livePodsStub{ok: false}
	patchLivePods(patches, stub)

	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))

	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, len(got.Status.Pods), 1)
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodRunning)
	_, remembered := r.vanishedPodsChecked.Load("w")
	assert.Equal(t, remembered, false, "a failed comparison must not spend the one pass")

	// So the next event tries again, and this time it establishes the answer.
	stub.live, stub.ok = map[string]struct{}{}, true
	assert.NilError(t, r.reconcileVanishedPods(context.Background(), monkeyClientSets(), w, &resourceMessage{action: ResourceAdd}))
	assert.Equal(t, stub.calls, 2)
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	assert.Equal(t, got.Status.Pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
}

// clientSetsWithK8s builds a client set whose data plane is the given clientset.
func clientSetsWithK8s(cs kubernetes.Interface) *ClusterClientSets {
	return &ClusterClientSets{
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c", cs),
	}
}

// meshObject builds a MonarchMesh carrying the ownership a worker pod inherits.
func meshObject(workloadID, groupID, resourceID, mainContainer string) *unstructured.Unstructured {
	mesh := &unstructured.Unstructured{Object: map[string]any{}}
	mesh.SetLabels(map[string]string{
		v1.WorkloadIdLabel: workloadID,
		v1.GroupIdLabel:    groupID,
	})
	mesh.SetAnnotations(map[string]string{
		v1.ResourceIdAnnotation:    resourceID,
		v1.MainContainerAnnotation: mainContainer,
	})
	return mesh
}

// meshWorkerPod builds a mesh worker pod, optionally already stamped with owner.
func meshWorkerPod(workloadID string) *corev1.Pod {
	labels := map[string]string{monarchMeshLabel: "mesh"}
	if workloadID != "" {
		labels[v1.WorkloadIdLabel] = workloadID
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "mesh-worker-0", Namespace: "ws", Labels: labels,
	}}
}

// patchMeshRead replaces the mesh read with a fixed answer and counts the reads.
func patchMeshRead(patches *gomonkey.Patches, mesh *unstructured.Unstructured, err error, reads *int) {
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_, _ string) (*unstructured.Unstructured, error) {
			if reads != nil {
				*reads++
			}
			return mesh, err
		})
}

// patchInformerPod replaces the informer lookup with a fixed object.
func patchInformerPod(patches *gomonkey.Patches, obj *unstructured.Unstructured) {
	patches.ApplyMethod(reflect.TypeOf(&ClusterClientSets{}), "GetResourceInformer",
		func(_ *ClusterClientSets, _ context.Context, _ schema.GroupVersionKind) (informers.GenericInformer, error) {
			return nil, nil
		})
	patches.ApplyFunc(jobutils.GetObjectByInformer,
		func(informers.GenericInformer, string, string) (*unstructured.Unstructured, error) {
			return obj, nil
		})
}

// A mesh worker pod carries no workload id, so a delete event can only reach its
// workload through the mesh name the pod itself is labelled with.
func TestHandlePodDeletingMeshPodCarriesMeshName(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetName("mesh-worker-0")
	obj.SetNamespace("ws")
	obj.SetLabels(map[string]string{monarchMeshLabel: "mesh"})
	deleted := metav1.NewTime(time.Now())
	obj.SetDeletionTimestamp(&deleted)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchInformerPod(patches, obj)
	seen := ""
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "removeWorkloadPod",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, message *resourceMessage) error {
			seen = message.meshName
			return nil
		})

	r := &SyncerReconciler{}
	res, err := r.handlePod(context.Background(), &resourceMessage{
		name: "mesh-worker-0", namespace: "ws", action: ResourceDeleting,
		gvk: schema.GroupVersionKind{Kind: "Pod"},
	}, monkeyClientSets())
	assert.NilError(t, err)
	assert.Equal(t, seen, "mesh")
	// A pod deleted moments ago is not force-deleted yet.
	assert.Assert(t, res.RequeueAfter > 0)
}

func TestHandlePodDeletePropagatesReleaseError(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetName("p1")
	obj.SetNamespace("ws")

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchInformerPod(patches, nil)
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "removeWorkloadPod",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, _ *resourceMessage) error {
			return errors.New("release failed")
		})

	r := &SyncerReconciler{}
	_, err := r.handlePod(context.Background(), &resourceMessage{
		name: "p1", namespace: "ws", action: ResourceDel,
		gvk: schema.GroupVersionKind{Kind: "Pod"},
	}, monkeyClientSets())
	assert.Assert(t, err != nil)
}

// Once ownership is stamped on the pod, the mesh is no longer read: the label is
// authoritative and survives the mesh being deleted.
func TestLockPodStatusForPodUsesStampedOwner(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	meshReads := 0
	patchMeshRead(patches, nil, errors.New("mesh must not be read"), &meshReads)

	r := &SyncerReconciler{}
	message := &resourceMessage{}
	unlock, err := r.lockPodStatusForPod(context.Background(), monkeyClientSets(),
		meshWorkerPod("w"), message)
	assert.NilError(t, err)
	unlock()
	assert.Equal(t, message.workloadId, "w")
	assert.Equal(t, message.meshName, "mesh")
	assert.Equal(t, message.namespace, "ws")
	assert.Equal(t, meshReads, 0)
}

// An unlabelled mesh pod resolves its owner from the mesh and stamps it, so the
// next event needs no mesh at all.
func TestLockPodStatusForPodStampsOwnerFromMesh(t *testing.T) {
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset(pod)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, meshObject("w", "1", "1", "main"), nil, nil)

	r := &SyncerReconciler{}
	message := &resourceMessage{}
	unlock, err := r.lockPodStatusForPod(context.Background(), clientSetsWithK8s(clientSet), pod, message)
	assert.NilError(t, err)
	unlock()
	assert.Equal(t, message.workloadId, "w")

	stamped, err := clientSet.CoreV1().Pods("ws").Get(context.Background(), pod.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, v1.GetWorkloadId(stamped), "w")
	assert.Equal(t, v1.GetGroupId(stamped), "1")
}

func TestLockPodStatusForPodPropagatesMeshReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	_, err := r.lockPodStatusForPod(context.Background(), monkeyClientSets(),
		meshWorkerPod(""), &resourceMessage{})
	assert.Assert(t, err != nil)
}

func TestLockPodStatusForPodPropagatesStampError(t *testing.T) {
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset(pod)
	clientSet.PrependReactor("patch", "pods",
		func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("patch rejected")
		})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, meshObject("w", "1", "1", "main"), nil, nil)

	r := &SyncerReconciler{}
	_, err := r.lockPodStatusForPod(context.Background(), clientSetsWithK8s(clientSet),
		pod, &resourceMessage{})
	assert.Assert(t, err != nil)
}

func TestResolvePodWorkloadIDPropagatesMeshReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	id, err := r.resolvePodWorkloadID(context.Background(), monkeyClientSets(),
		&resourceMessage{meshName: "mesh", namespace: "ws"})
	assert.Assert(t, err != nil)
	assert.Equal(t, id, "")
}

func TestGetAdminWorkloadAndSyncPodStampsMeshPod(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).Build()
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset(pod)

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, meshObject("w", "2", "1", "main"), nil, nil)

	r := &SyncerReconciler{Client: cl}
	got, err := r.getAdminWorkloadAndSyncPod(context.Background(), clientSetsWithK8s(clientSet),
		pod, &resourceMessage{dispatchCount: 3})
	assert.NilError(t, err)
	assert.Assert(t, got != nil)
	assert.Equal(t, got.Name, "w")
	assert.Equal(t, v1.GetWorkloadDispatchCnt(got), 3)
	assert.Equal(t, v1.GetWorkloadId(pod), "w")
}

func TestGetAdminWorkloadAndSyncPodPropagatesMeshReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	_, err := r.getAdminWorkloadAndSyncPod(context.Background(), monkeyClientSets(),
		meshWorkerPod(""), &resourceMessage{})
	assert.Assert(t, err != nil)
}

// Ownership is stamped against the resource version the event carried, so an old
// event cannot label a same-name replacement pod.
func TestPersistMeshPodOwnershipGuardsAgainstReplacement(t *testing.T) {
	pod := meshWorkerPod("")
	pod.ResourceVersion = "7"
	clientSet := k8sfake.NewSimpleClientset(pod)
	patchBody := ""
	clientSet.PrependReactor("patch", "pods",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			patchBody = string(action.(k8stesting.PatchAction).GetPatch())
			return true, pod, nil
		})

	r := &SyncerReconciler{}
	assert.NilError(t, r.persistMeshPodOwnership(context.Background(),
		clientSetsWithK8s(clientSet), pod, "w", "", "", ""))
	assert.Assert(t, strings.Contains(patchBody, `"resourceVersion":"7"`), patchBody)
	// Nothing to carry beyond the workload id, so no annotations are written.
	assert.Assert(t, !strings.Contains(patchBody, "annotations"), patchBody)
}

func TestPersistMeshPodOwnershipPropagatesPatchError(t *testing.T) {
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset(pod)
	clientSet.PrependReactor("patch", "pods",
		func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("patch rejected")
		})

	r := &SyncerReconciler{}
	err := r.persistMeshPodOwnership(context.Background(), clientSetsWithK8s(clientSet),
		pod, "w", "1", "1", "main")
	assert.Assert(t, err != nil)
}

// A pod deleted before the stamp lands leaves nothing to own; that is not an error.
func TestPersistMeshPodOwnershipToleratesVanishedPod(t *testing.T) {
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset()

	r := &SyncerReconciler{}
	assert.NilError(t, r.persistMeshPodOwnership(context.Background(),
		clientSetsWithK8s(clientSet), pod, "w", "1", "1", "main"))
	assert.Equal(t, v1.GetWorkloadId(pod), "w")
}

func TestRepairNodeUsagePropagatesPatchError(t *testing.T) {
	w, _, _ := settledPodWorkload([]v1.NodePodUsage{{Node: "", Active: map[string]int{"0": 1}}})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(jobutils.PatchWorkloadStatusFields,
		func(_ context.Context, _ ctrlclient.Client, _ *v1.Workload, _ map[string]any) error {
			return errors.New("patch rejected")
		})

	patched, err := offloadedSyncer(t).repairNodeUsage(context.Background(), w)
	assert.Assert(t, err != nil)
	assert.Equal(t, patched, false)
}

func TestHandleMonarchMeshAddPropagatesReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	_, err := r.handleMonarchMesh(context.Background(), monkeyClientSets(),
		&resourceMessage{action: ResourceAdd, name: "mesh", namespace: "ws"})
	assert.Assert(t, err != nil)
}

func TestHandleMonarchMeshDeletePropagatesReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	_, err := r.handleMonarchMesh(context.Background(), monkeyClientSets(), &resourceMessage{
		action: ResourceDel, name: "mesh", namespace: "ws", workloadId: "w", groupId: "1",
	})
	assert.Assert(t, err != nil)
}

func TestHandleMonarchMeshDeleteRejectsUnreadableGroupId(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, apierrors.NewNotFound(
		schema.GroupResource{Resource: "monarchmeshes"}, "mesh"), nil)

	r := &SyncerReconciler{}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			workloadId: "w", groupId: "not-a-number",
		})
	assert.Assert(t, err != nil)
}

// A workload that is already gone owns no records, so the mesh is simply released.
func TestHandleMonarchMeshDeleteReleasesMeshWithoutWorkload(t *testing.T) {
	mesh := &unstructured.Unstructured{Object: map[string]any{}}
	mesh.SetUID(apitypes.UID("mesh-uid"))
	mesh.SetFinalizers([]string{v1.MonarchMeshFinalizer})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, mesh, nil, nil)
	finalizerRemoved := false
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, _ []byte) error {
			finalizerRemoved = true
			return nil
		})

	r := &SyncerReconciler{Client: ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).Build()}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.NilError(t, err)
	assert.Equal(t, finalizerRemoved, true)
}

func TestHandleMonarchMeshDeleteRejectsNonMonarchWorkload(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).Build()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, apierrors.NewNotFound(
		schema.GroupResource{Resource: "monarchmeshes"}, "mesh"), nil)

	r := &SyncerReconciler{Client: cl}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.Assert(t, err != nil)
}

// A retry after the records were already released has no pod field left to write,
// and must not fall into the full status write.
func TestHandleMonarchMeshDeleteRepairsAggregateWhenAlreadyReleased(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.Kind = common.MonarchJob
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "mesh-1", ResourceId: 1, GroupId: 1, Phase: corev1.PodPhase(v1.WorkloadStopped)},
	}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, apierrors.NewNotFound(
		schema.GroupResource{Resource: "monarchmeshes"}, "mesh"), nil)
	statusWritten := false
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "patchWorkloadPodStatus",
		func(_ *SyncerReconciler, _ context.Context, _ *v1.Workload, _ map[string]any) error {
			statusWritten = true
			return nil
		})

	r := &SyncerReconciler{Client: cl}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.NilError(t, err)
	assert.Equal(t, statusWritten, false)
}

func TestHandleMonarchMeshDeletePropagatesStatusWriteError(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.Kind = common.MonarchJob
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "mesh-1", ResourceId: 1, GroupId: 1, Phase: corev1.PodRunning},
	}
	cl := ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, apierrors.NewNotFound(
		schema.GroupResource{Resource: "monarchmeshes"}, "mesh"), nil)
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "patchWorkloadPodStatus",
		func(_ *SyncerReconciler, _ context.Context, _ *v1.Workload, _ map[string]any) error {
			return errors.New("status write rejected")
		})

	r := &SyncerReconciler{Client: cl}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.Assert(t, err != nil)
}

func TestEnsureMonarchMeshFinalizerIsIdempotent(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patched := false
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, _ []byte) error {
			patched = true
			return nil
		})

	assert.NilError(t, ensureMonarchMeshFinalizer(context.Background(), monkeyClientSets(), nil))
	mesh := &unstructured.Unstructured{Object: map[string]any{}}
	mesh.SetFinalizers([]string{v1.MonarchMeshFinalizer})
	assert.NilError(t, ensureMonarchMeshFinalizer(context.Background(), monkeyClientSets(), mesh))
	assert.Equal(t, patched, false)
}

// Removing the SaFE finalizer must leave whatever else holds the mesh, and must
// be written against the version that was read.
func TestRemoveMonarchMeshFinalizerKeepsForeignFinalizers(t *testing.T) {
	mesh := &unstructured.Unstructured{Object: map[string]any{}}
	mesh.SetFinalizers([]string{"other.io/keep", v1.MonarchMeshFinalizer})
	mesh.SetResourceVersion("9")

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	body := ""
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, patch []byte) error {
			body = string(patch)
			return nil
		})

	assert.NilError(t, removeMonarchMeshFinalizer(context.Background(), monkeyClientSets(), mesh))
	assert.Assert(t, strings.Contains(body, "other.io/keep"), body)
	assert.Assert(t, !strings.Contains(body, v1.MonarchMeshFinalizer), body)
	assert.Assert(t, strings.Contains(body, `"resourceVersion":"9"`), body)
}

func TestRemoveMonarchMeshFinalizerSkipsWhenAbsent(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patched := false
	patches.ApplyFunc(jobutils.PatchObject,
		func(_ context.Context, _ *commonclient.ClientFactory,
			_ *unstructured.Unstructured, _ []byte) error {
			patched = true
			return nil
		})

	assert.NilError(t, removeMonarchMeshFinalizer(context.Background(), monkeyClientSets(), nil))
	assert.NilError(t, removeMonarchMeshFinalizer(context.Background(), monkeyClientSets(),
		&unstructured.Unstructured{Object: map[string]any{}}))
	assert.Equal(t, patched, false)
}

// An unsynced cache cannot say the mesh pods are gone, and releasing records on
// that answer would stop pods that are running.
func TestMeshPodsRemainUnknownWhenCacheUnsynced(t *testing.T) {
	meshPod := podInCache("ws", "mesh-worker-0", "")
	meshPod.SetLabels(map[string]string{monarchMeshLabel: "mesh"})

	remain, known, err := meshPodsRemain(context.Background(),
		clientSetsWithPodCache(t, false, meshPod), "ws", "mesh")
	assert.NilError(t, err)
	assert.Equal(t, known, false)
	assert.Equal(t, remain, false)
}

// Once a mesh pod carries the workload id, its own label decides ownership and
// the mesh object is never read -- which is what keeps a deleted mesh from
// making its pods unattributable.
func TestLivePodNamesTrustsStampedMeshPods(t *testing.T) {
	w := dispatchedWorkloadWithPods("mj", time.Hour,
		podRecord("mj-mesh-0-worker-0", "n1", corev1.PodRunning, time.Hour),
		podRecord("other-mesh-0-worker-0", "n1", corev1.PodRunning, time.Hour))
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.MonarchJob}

	mine := podInCache("ws", "mj-mesh-0-worker-0", "mj")
	mine.SetLabels(map[string]string{monarchMeshLabel: "mj-mesh-0", v1.WorkloadIdLabel: "mj"})
	stranger := podInCache("ws", "other-mesh-0-worker-0", "another")
	stranger.SetLabels(map[string]string{monarchMeshLabel: "other-mesh-0", v1.WorkloadIdLabel: "another"})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	meshReads := 0
	patchMeshRead(patches, nil, errors.New("mesh must not be read"), &meshReads)

	r := &SyncerReconciler{}
	live, ok := r.livePodNames(context.Background(),
		clientSetsWithPodCache(t, true, mine, stranger), w)

	assert.Equal(t, ok, true)
	assert.Equal(t, meshReads, 0)
	_, hasMine := live["mj-mesh-0-worker-0"]
	assert.Equal(t, hasMine, true)
	_, hasStranger := live["other-mesh-0-worker-0"]
	assert.Equal(t, hasStranger, false)
}

func TestUpdateAdminWorkloadByPodPropagatesLockError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": "mesh-worker-0", "namespace": "ws",
			"labels": map[string]any{monarchMeshLabel: "mesh"},
		},
	}}

	r := &SyncerReconciler{}
	_, err := r.updateAdminWorkloadByPod(context.Background(), monkeyClientSets(), obj, &resourceMessage{})
	assert.Assert(t, err != nil)
}

// A pod whose labels are already gone is still attributed through the mesh name
// the event carried, and a mesh that cannot be read has to surface as an error.
func TestLockPodStatusForPodPropagatesMessageMeshError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, errors.New("mesh unreachable"), nil)

	r := &SyncerReconciler{}
	_, err := r.lockPodStatusForPod(context.Background(), monkeyClientSets(),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mesh-worker-0", Namespace: "ws"}},
		&resourceMessage{meshName: "mesh", namespace: "ws"})
	assert.Assert(t, err != nil)
}

func TestGetAdminWorkloadAndSyncPodPropagatesStampError(t *testing.T) {
	pod := meshWorkerPod("")
	clientSet := k8sfake.NewSimpleClientset(pod)
	clientSet.PrependReactor("patch", "pods",
		func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("patch rejected")
		})

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, meshObject("w", "1", "1", "main"), nil, nil)

	r := &SyncerReconciler{}
	_, err := r.getAdminWorkloadAndSyncPod(context.Background(), clientSetsWithK8s(clientSet),
		pod, &resourceMessage{})
	assert.Assert(t, err != nil)
}

func TestHandleMonarchMeshDeletePropagatesWorkloadReadError(t *testing.T) {
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patchMeshRead(patches, nil, apierrors.NewNotFound(
		schema.GroupResource{Resource: "monarchmeshes"}, "mesh"), nil)
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getAdminWorkload",
		func(_ *SyncerReconciler, _ context.Context, _ string) (*v1.Workload, error) {
			return nil, errors.New("workload unreadable")
		})

	r := &SyncerReconciler{}
	_, err := r.handleMonarchMesh(context.Background(), clientSetsWithPodCache(t, true),
		&resourceMessage{
			action: ResourceDel, name: "mesh", namespace: "ws",
			uid: apitypes.UID("mesh-uid"), workloadId: "w", groupId: "1",
		})
	assert.Assert(t, err != nil)
}

// A mesh delete event routes to the mesh handler rather than the pod or job one.
func TestDoRoutesMonarchMeshEvents(t *testing.T) {
	mgr := commonutils.NewObjectManager()
	assert.NilError(t, mgr.Add("c1", newTestClientSets()))

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	routed := false
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "handleMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			_ *resourceMessage) (ctrlruntime.Result, error) {
			routed = true
			return ctrlruntime.Result{}, nil
		})

	r := &SyncerReconciler{clusterClientSets: mgr}
	_, err := r.Do(context.Background(), &resourceMessage{
		cluster: "c1", name: "mesh", namespace: "ws",
		gvk: schema.GroupVersionKind{Kind: common.MonarchMesh},
	})
	assert.NilError(t, err)
	assert.Equal(t, routed, true)
}

func TestUpdateCICDScalingRunnerSetPhase_PreservesEndedWorkload(t *testing.T) {
	for _, phase := range []v1.WorkloadPhase{v1.WorkloadFailed, v1.WorkloadSucceeded, v1.WorkloadStopped} {
		for _, podPhase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodPending, corev1.PodFailed} {
			w := &v1.Workload{Status: v1.WorkloadStatus{Phase: phase, Message: "terminal diagnostic"}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{appComponent: scaleSetListener}}, Status: corev1.PodStatus{Phase: podPhase}}
			updateCICDScalingRunnerSetPhase(w, pod)
			assert.Equal(t, w.Status.Phase, phase)
			assert.Equal(t, w.Status.Message, "terminal diagnostic")
		}
	}
}

func TestSyncExternalWaitCondition(t *testing.T) {
	msg := "In queue - waiting for scale-up - 0/21 nodes are available"

	queued := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "queued"}}
	if !syncExternalWaitCondition(queued, msg) {
		t.Fatal("expected a new AdminScheduling condition")
	}
	if queued.Status.Conditions[0].Type != string(v1.AdminScheduling) ||
		queued.Status.Conditions[0].Reason != "run_1_times" {
		t.Fatalf("queued condition: %+v", queued.Status.Conditions[0])
	}

	dispatched := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "dispatched"},
		Status:     v1.WorkloadStatus{Phase: v1.WorkloadNotReady},
	}
	v1.SetAnnotation(dispatched, v1.WorkloadScheduledAnnotation, "t")
	v1.SetAnnotation(dispatched, v1.WorkloadDispatchedAnnotation, "t")
	v1.SetLabel(dispatched, v1.WorkloadDispatchCntLabel, "1")
	if !syncExternalWaitCondition(dispatched, msg) {
		t.Fatal("expected a K8sNotReady condition")
	}
	if len(dispatched.Status.Conditions) != 1 ||
		dispatched.Status.Conditions[0].Type != string(v1.K8sNotReady) ||
		dispatched.Status.Conditions[0].Reason != "run_1_times" {
		t.Fatalf("dispatched condition: %+v", dispatched.Status.Conditions)
	}
	if syncExternalWaitCondition(dispatched, msg) {
		t.Fatal("same wait must not append another condition")
	}

	running := dispatched.DeepCopy()
	running.Status.Phase = v1.WorkloadRunning
	v1.SetLabel(running, v1.WorkloadDispatchCntLabel, "2")
	if !syncExternalWaitCondition(running, msg) ||
		running.Status.Conditions[len(running.Status.Conditions)-1].Type != string(v1.K8sRunning) ||
		running.Status.Conditions[len(running.Status.Conditions)-1].Reason != "run_2_times" {
		t.Fatalf("retry condition: %+v", running.Status.Conditions)
	}
}

func TestExternalUnschedulableMessage(t *testing.T) {
	w := &v1.Workload{
		Status: v1.WorkloadStatus{
			ExternalExecution: &v1.WorkloadExternalExecution{
				PlacementMode: v1.ExternalPlacementKubeScheduler,
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ws"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: "0/2 nodes are available",
			}},
		},
	}
	got := externalUnschedulableMessage(w, pod)
	if !strings.HasPrefix(got, "In queue - waiting for scale-up") ||
		!strings.Contains(got, "0/2 nodes are available") {
		t.Fatalf("got %q", got)
	}

	claim := w.DeepCopy()
	claim.Status.ExternalExecution.PlacementMode = v1.ExternalPlacementClaim
	if externalUnschedulableMessage(claim, pod) != "" {
		t.Fatal("claim path must not set scale-up message")
	}

	running := pod.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	if externalUnschedulableMessage(w, running) != "" {
		t.Fatal("running pod must not set scale-up message")
	}

	w.Status.Message = externalWaitingScaleUpPrefix + " - 0/2 nodes are available"
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 2}}
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "p0", Phase: corev1.PodRunning, AdminNodeName: "n0"},
		{PodId: "p1", Phase: corev1.PodPending, AdminNodeName: ""},
	}
	if shouldClearExternalScaleUpMessage(w, running) {
		t.Fatal("must not clear scale-up message while a sibling is still unscheduled")
	}
	w.Status.Pods[1] = v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning, AdminNodeName: "n1"}
	if !shouldClearExternalScaleUpMessage(w, running) {
		t.Fatal("all assigned pods must clear stale scale-up message")
	}
}

func TestExternalWaitingMessageIncludesEvent(t *testing.T) {
	w := &v1.Workload{
		Status: v1.WorkloadStatus{
			ExternalExecution: &v1.WorkloadExternalExecution{
				PlacementMode: v1.ExternalPlacementKubeScheduler,
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ws"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonUnschedulable,
				Message: "0/1 nodes are available",
			}},
		},
	}
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "p1.1", Namespace: "ws"},
		InvolvedObject: corev1.ObjectReference{
			Kind: "Pod", Name: "p1", Namespace: "ws",
		},
		Type:    corev1.EventTypeNormal,
		Reason:  "TriggeredScaleUp",
		Message: "pod triggered scale-up",
	}
	cs := k8sfake.NewSimpleClientset(ev)
	sets := &ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", cs))

	got := externalWaitingMessage(context.Background(), sets, w, pod)
	if !strings.Contains(got, "0/1 nodes are available") ||
		!strings.Contains(got, "TriggeredScaleUp") ||
		!strings.Contains(got, "pod triggered scale-up") {
		t.Fatalf("got %q", got)
	}
}

var disruptionTime = metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

const taintManagerMessage = "Taint manager: deleting due to NoExecute taint"

func taintManagerCondition() corev1.PodCondition {
	return corev1.PodCondition{
		Type:               corev1.DisruptionTarget,
		Status:             corev1.ConditionTrue,
		Reason:             "DeletionByTaintManager",
		Message:            taintManagerMessage,
		LastTransitionTime: disruptionTime,
	}
}

func wantTaintManager() string {
	return "DisruptionTarget: DeletionByTaintManager (" +
		timeutil.FormatRFC3339(disruptionTime.Time) + "): " + taintManagerMessage
}

// disruptedPodObject is the pod as the informer delivers it: unstructured, with
// the workload labels the event handler routes on.
func disruptedPodObject(t *testing.T, conditions ...corev1.PodCondition) *unstructured.Unstructured {
	t.Helper()
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "p1", Namespace: "ns", UID: "pod-uid",
			Labels: map[string]string{v1.WorkloadIdLabel: "w"},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: conditions},
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	assert.NilError(t, err)
	return &unstructured.Unstructured{Object: m}
}

func disruptionWorkload(t *testing.T, pods ...v1.WorkloadPod) ctrlclient.Client {
	t.Helper()
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.MaxRetry = 3
	w.Status.Pods = pods
	return ctrlfake.NewClientBuilder().
		WithScheme(syncerScheme(t)).
		WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).
		Build()
}

// eventMessage runs an informer event through the real event handler and
// returns the message it queues.
func eventMessage(t *testing.T, obj *unstructured.Unstructured, action string) *resourceMessage {
	t.Helper()
	var got *resourceMessage
	cs := &ClusterClientSets{name: "c", handler: func(m *resourceMessage) { got = m }}
	cs.handleResource(context.Background(), obj, obj, action)
	assert.Assert(t, got != nil)
	return got
}

// handlePodWithInformer runs handlePod with the informer cache answering cached.
func handlePodWithInformer(t *testing.T, r *SyncerReconciler, msg *resourceMessage, cached *unstructured.Unstructured) {
	t.Helper()
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(&ClusterClientSets{}), "GetResourceInformer",
		func(_ *ClusterClientSets, _ context.Context, _ schema.GroupVersionKind) (informers.GenericInformer, error) {
			return nil, nil
		})
	patches.ApplyFunc(jobutils.GetObjectByInformer,
		func(informers.GenericInformer, string, string) (*unstructured.Unstructured, error) {
			return cached, nil
		})
	_, err := r.handlePod(context.Background(), msg, monkeyClientSets())
	assert.NilError(t, err)
}

func getWorkloadPods(t *testing.T, cl ctrlclient.Client) []v1.WorkloadPod {
	t.Helper()
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, got))
	return got.Status.Pods
}

// The taint manager evicts a pod off a node taken out of service. By the time
// the delete event is processed the pod is gone from the informer cache, so the
// reason must come from the object the delete event carried.
func TestPodDisruptionTaintManagerEvictionOnDeletedPod(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning})
	r := &SyncerReconciler{Client: cl}

	msg := eventMessage(t, disruptedPodObject(t, taintManagerCondition()), ResourceDel)
	handlePodWithInformer(t, r, msg, nil)

	pods := getWorkloadPods(t, cl)
	assert.Equal(t, len(pods), 1)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantTaintManager())
}

// While the pod is still terminating, the informer's current object is read.
func TestPodDisruptionTaintManagerEvictionOnTerminatingPod(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning})
	r := &SyncerReconciler{Client: cl}

	cached := disruptedPodObject(t, taintManagerCondition())
	now := metav1.Now()
	cached.SetDeletionTimestamp(&now)
	// The queued message predates the condition; the cache has it.
	msg := eventMessage(t, disruptedPodObject(t), ResourceUpdate)
	handlePodWithInformer(t, r, msg, cached)

	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantTaintManager())
}

// The kubelet terminates the pod itself and it ends Failed: the pod-level
// reason and the DisruptionTarget are both kept.
func TestPodDisruptionKubeletTerminationFailed(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase:   corev1.PodFailed,
		Reason:  "Terminated",
		Message: "Pod was terminated in response to imminent node shutdown.",
		Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionFalse,
		}, {
			Type:               corev1.DisruptionTarget,
			Status:             corev1.ConditionTrue,
			Reason:             "TerminationByKubelet",
			Message:            "Pod was terminated in response to imminent node shutdown.",
			LastTransitionTime: disruptionTime,
		}},
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, &v1.Workload{}, pod, wp, "main")
	assert.Equal(t, wp.FailedMessage,
		"Terminated, Pod was terminated in response to imminent node shutdown.; "+
			"DisruptionTarget: TerminationByKubelet ("+timeutil.FormatRFC3339(disruptionTime.Time)+"): "+
			"Pod was terminated in response to imminent node shutdown.")
}

// Without a True DisruptionTarget nothing changes, on either path.
func TestPodDisruptionAbsentLeavesMessageUnchanged(t *testing.T) {
	notTrue := taintManagerCondition()
	notTrue.Status = corev1.ConditionFalse

	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodFailed, Reason: "OOMKilled", Message: "out of memory",
		Conditions: []corev1.PodCondition{notTrue},
	}}
	wp := &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, &v1.Workload{}, pod, wp, "main")
	assert.Equal(t, wp.FailedMessage, "OOMKilled, out of memory")

	running := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{taintManagerCondition()},
	}}
	wp = &v1.WorkloadPod{}
	buildPodTerminatedInfo(context.Background(), nil, &v1.Workload{}, running, wp, "main")
	assert.Equal(t, wp.FailedMessage, "")

	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning})
	r := &SyncerReconciler{Client: cl}
	msg := eventMessage(t, disruptedPodObject(t, notTrue), ResourceDel)
	assert.Equal(t, msg.disruption, "")
	handlePodWithInformer(t, r, msg, nil)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, "")
}

// A record that already ended with its own failedMessage gains the
// DisruptionTarget when the delete event carries one; both are kept, and a
// repeated event does not add it twice.
func TestPodDisruptionKeepsExistingFailedMessage(t *testing.T) {
	cl := disruptionWorkload(t,
		v1.WorkloadPod{PodId: "p1", Phase: corev1.PodFailed, FailedMessage: "Error, exit 1"})
	r := &SyncerReconciler{Client: cl}

	obj := disruptedPodObject(t, taintManagerCondition())
	handlePodWithInformer(t, r, eventMessage(t, obj, ResourceDel), nil)
	handlePodWithInformer(t, r, eventMessage(t, obj, ResourceDel), nil)

	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodFailed)
	assert.Equal(t, pods[0].FailedMessage, "Error, exit 1; "+wantTaintManager())
}

var (
	firstStart  = metav1.NewTime(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	secondStart = metav1.NewTime(time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC))
)

// samePod is a pod named p1 in the given phase, started at start (unset when nil).
func samePod(phase corev1.PodPhase, start *metav1.Time, conditions ...corev1.PodCondition) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns"},
		Status:     corev1.PodStatus{Phase: phase, StartTime: start, Conditions: conditions},
	}
}

// seePod runs a live pod's update through the pod record path and stores the
// result, as updateAdminWorkloadByPod does.
func seePod(t *testing.T, r *SyncerReconciler, cl ctrlclient.Client, pod *corev1.Pod) {
	t.Helper()
	w := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w"}, w))
	if _, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, nil); updated {
		assert.NilError(t, r.patchWorkloadPodStatus(context.Background(), w, nil))
	}
}

// The ordering a controller that recreates its pod produces: the Eviction API
// takes the pod, the controller creates a pod of the same name, and the owner
// then stops the workload. The workload ends Stopped, and its pod record must
// still say a disruption took the pod.
func TestEvictedPodReplacedThenStoppedKeepsDisruption(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(firstStart.Time)})
	r := &SyncerReconciler{Client: cl}

	evicting := disruptedPodObject(t, evictionCondition())
	now := metav1.Now()
	evicting.SetDeletionTimestamp(&now)
	handlePodWithInformer(t, r, eventMessage(t, evicting, ResourceUpdate), evicting)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantEviction())

	// The replacement is seen pending, then running; neither update repeats
	// or loses the earlier pod's condition.
	seePod(t, r, cl, samePod(corev1.PodPending, nil))
	seePod(t, r, cl, samePod(corev1.PodRunning, &secondStart))
	seePod(t, r, cl, samePod(corev1.PodRunning, &secondStart, corev1.PodCondition{
		Type: corev1.PodReady, Status: corev1.ConditionTrue}))
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, len(pods), 1)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].StartTime, timeutil.FormatRFC3339(secondStart.Time))
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	// The owner stops the workload: the replacement is deleted with no
	// disruption of its own.
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t), ResourceDel), nil)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())
}

// A pod that is restarted under the same name and stopped, with no disruption
// anywhere, ends as a clean stop.
func TestSameNameRestartWithoutDisruptionStaysClean(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(firstStart.Time)})
	r := &SyncerReconciler{Client: cl}

	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t), ResourceDel), nil)
	seePod(t, r, cl, samePod(corev1.PodRunning, &secondStart))
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t), ResourceDel), nil)

	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, "")
}

// A replacement that is itself disrupted records its own condition next to the
// earlier pod's, and a later pod carries only the latest.
func TestDisruptedReplacementRecordsItsOwn(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodPhase(v1.WorkloadStopped),
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()})
	r := &SyncerReconciler{Client: cl}

	seePod(t, r, cl, samePod(corev1.PodRunning, &secondStart))
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t, taintManagerCondition()), ResourceDel), nil)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction()+"; "+wantTaintManager())

	seePod(t, r, cl, samePod(corev1.PodPending, nil))
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantTaintManager())
}

// Further updates of the pod that ended with a disruption are the same pod:
// its own condition is not turned into an earlier pod's.
func TestSamePodIsNotItsOwnEarlierPod(t *testing.T) {
	old := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()}
	cur := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, wantEviction())

	// A running record is not an ended pod either.
	old.Phase = corev1.PodRunning
	cur = &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, "")
}

// A later pod that has already ended when it is first seen is told apart from
// the earlier one by its start time.
func TestEndedLaterPodCarriesEarlierDisruption(t *testing.T) {
	old := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()}
	cur := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodFailed,
		StartTime: timeutil.FormatRFC3339(secondStart.Time), FailedMessage: "Error, exit 1"}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, "Error, exit 1; "+earlierPodPrefix+wantEviction())
}

// A later pod first seen in the phase the old record ended in, on the same
// node, is still told apart by its start time rather than skipped as unchanged.
func TestLaterPodInSamePhaseIsNotSkipped(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadRunning
	w.Status.Pods = []v1.WorkloadPod{{PodId: "p1", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()}}
	r := &SyncerReconciler{}
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w,
		samePod(corev1.PodSucceeded, &secondStart), nil)
	assert.Equal(t, updated, true)
	assert.Equal(t, w.Status.Pods[0].StartTime, timeutil.FormatRFC3339(secondStart.Time))
	assert.Equal(t, w.Status.Pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	// The same pod seen again is unchanged.
	_, _, updated = r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w,
		samePod(corev1.PodSucceeded, &secondStart), nil)
	assert.Equal(t, updated, false)
}

// An earlier pod's condition says nothing about how a later one ended: a
// single-pod object reporting success from a record that carries only that is
// a success.
func TestEarlierPodDisruptionDoesNotFailASuccess(t *testing.T) {
	assertSucceeded(t, runObjectSucceeded(t, 1, []v1.WorkloadPod{{PodId: "p1", StartTime: recordStartTime,
		Phase: corev1.PodSucceeded, FailedMessage: earlierPodPrefix + wantEviction()}}))
	// The record's own condition still decides.
	assertDisruptedFailed(t, runObjectSucceeded(t, 1, []v1.WorkloadPod{{PodId: "p1", StartTime: recordStartTime,
		Phase:         corev1.PodPhase(v1.WorkloadStopped),
		FailedMessage: earlierPodPrefix + wantTaintManager() + "; " + wantEviction()}}))
}

func TestPodDisruptions(t *testing.T) {
	for _, tc := range []struct{ message, own, earlier string }{
		{"", "", ""},
		{"OOMKilled, out of memory", "", ""},
		{wantEviction(), wantEviction(), ""},
		{"Error, exit 1; " + wantEviction(), wantEviction(), ""},
		{earlierPodPrefix + wantEviction(), "", wantEviction()},
		{earlierPodPrefix + wantEviction() + "; " + wantTaintManager(), wantTaintManager(), wantEviction()},
		{wantTaintManager() + "; " + earlierPodPrefix + wantEviction(), wantTaintManager(), wantEviction()},
		// A condition's message is free text and may hold "; ".
		{wantSemicolon(), wantSemicolon(), ""},
		{"Error, exit 1; " + wantSemicolon(), wantSemicolon(), ""},
		{earlierPodPrefix + wantSemicolon() + "; " + wantEviction(), wantEviction(), wantSemicolon()},
		{"Error, exit 1; " + wantSemicolon() + "; " + earlierPodPrefix + wantSemicolon(), wantSemicolon(), wantSemicolon()},
		// Only a part that starts at a prefix is one.
		{"Error, see DisruptionTarget: none", "", ""},
	} {
		own, earlier := podDisruptions(tc.message)
		assert.Equal(t, own, tc.own, tc.message)
		assert.Equal(t, earlier, tc.earlier, tc.message)
	}
}

// wantSemicolon is a formatted DisruptionTarget whose message holds "; ".
func wantSemicolon() string {
	c := evictionCondition()
	c.Message = "Eviction API: evicting; node n1 is drained; reason: maintenance"
	return formatDisruptionTarget(&c)
}

// A condition message holding "; " is carried whole to a later pod, and decides
// a success whole.
func TestDisruptionMessageWithSeparatorIsKeptWhole(t *testing.T) {
	old := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodPhase(v1.WorkloadStopped),
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantSemicolon()}
	cur := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, earlierPodPrefix+wantSemicolon())

	w := runObjectSucceeded(t, 1, []v1.WorkloadPod{{PodId: "p1", StartTime: recordStartTime,
		Phase:         corev1.PodPhase(v1.WorkloadStopped),
		FailedMessage: earlierPodPrefix + wantEviction() + "; " + wantSemicolon()}})
	assert.Equal(t, w.Status.Phase, v1.WorkloadFailed)
	failed := conditionOf(w, v1.K8sFailed)
	assert.Assert(t, failed != nil)
	assert.Equal(t, failed.Message, disruptedSuccessMessage("p1", wantSemicolon(), objectSucceededMessage))
}

// A pod that never started, as one PodGC took while Pending, leaves a record
// with no start time. A later pod of the same name first seen ended is another
// pod, and carries the earlier one's disruption.
func TestNeverStartedPodDisruptionIsCarried(t *testing.T) {
	for _, start := range []string{"", timeutil.FormatRFC3339(secondStart.Time)} {
		old := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodPhase(v1.WorkloadStopped),
			FailedMessage: wantEviction()}
		cur := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodFailed, StartTime: start,
			FailedMessage: "Error, exit 1"}
		carryEarlierDisruption(old, cur)
		assert.Equal(t, cur.FailedMessage, "Error, exit 1; "+earlierPodPrefix+wantEviction(), start)
	}
}

// The same pod that never started, seen again ended, holds its disruption as
// its own and does not carry it a second time as an earlier pod's.
func TestNeverStartedSamePodIsNotItsOwnEarlierPod(t *testing.T) {
	old := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodFailed, FailedMessage: "Evicted; " + wantEviction()}
	cur := &v1.WorkloadPod{PodId: "p1", Phase: corev1.PodFailed, FailedMessage: "Evicted; " + wantEviction()}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, "Evicted; "+wantEviction())
}

// Once the workload has ended, a later pod of the same name replaces the record
// whatever disruption it carries, and carries that disruption on as the earlier
// pod's.
func TestEndedWorkloadRecordsLaterPodCarryingDisruption(t *testing.T) {
	ended := func(message string) *v1.Workload {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
		w.Status.Phase = v1.WorkloadStopped
		w.Status.Pods = []v1.WorkloadPod{{PodId: "p1", Phase: corev1.PodPhase(v1.WorkloadStopped),
			StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: message}}
		return w
	}
	r := &SyncerReconciler{}
	w := ended(earlierPodPrefix + wantEviction())
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w,
		samePod(corev1.PodRunning, &secondStart), nil)
	assert.Equal(t, updated, true)
	assert.Equal(t, w.Status.Pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, w.Status.Pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	w = ended(wantEviction())
	_, _, updated = r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w,
		samePod(corev1.PodRunning, &secondStart), nil)
	assert.Equal(t, updated, true)
	assert.Equal(t, w.Status.Pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, w.Status.Pods[0].FailedMessage, earlierPodPrefix+wantEviction())
}

// Two pods of the same name can start in the same second, which is all a
// record's start time holds. The record carries the pod's uid, which tells
// them apart.
func TestSameSecondLaterPodIsToldByUid(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadRunning
	w.Status.Pods = []v1.WorkloadPod{{PodId: "p1", PodUid: "u1", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(firstStart.Time), FailedMessage: wantEviction()}}
	later := samePod(corev1.PodSucceeded, &firstStart)
	later.UID = "u2"
	r := &SyncerReconciler{}
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, later, nil)
	assert.Equal(t, updated, true)
	assert.Equal(t, w.Status.Pods[0].PodUid, "u2")
	assert.Equal(t, w.Status.Pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	// The same pod seen again is unchanged.
	_, _, updated = r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, later, nil)
	assert.Equal(t, updated, false)
}

// The uid decides which pod a record describes, whatever the start times and
// phases say.
func TestCarryTellsPodsByUid(t *testing.T) {
	start := timeutil.FormatRFC3339(firstStart.Time)
	old := &v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodSucceeded, StartTime: start,
		FailedMessage: wantEviction()}
	cur := &v1.WorkloadPod{PodId: "p1", PodUid: "u2", Phase: corev1.PodSucceeded, StartTime: start}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, earlierPodPrefix+wantEviction())

	// The delete path stopped the record of a pod still seen running: the same
	// pod, which keeps its condition as its own.
	old = &v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodPhase(v1.WorkloadStopped), StartTime: start,
		FailedMessage: wantEviction()}
	cur = &v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodRunning, StartTime: start}
	carryEarlierDisruption(old, cur)
	assert.Equal(t, cur.FailedMessage, wantEviction())
}

// The delete of an earlier pod of the same name, processed after the record of
// a clean replacement was written, neither stops the replacement's record nor
// gives it the earlier pod's disruption as its own: that is kept as the
// earlier pod's.
func TestEarlierPodsDeleteLeavesReplacementRecord(t *testing.T) {
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "replacement-uid", Phase: corev1.PodSucceeded,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)})
	r := &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t, evictionCondition()), ResourceDel), nil)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodSucceeded)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())
	// It replaces an older earlier pod's, and is not repeated.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "replacement-uid", Phase: corev1.PodRunning,
		FailedMessage: "Error, exit 1; " + earlierPodPrefix + wantTaintManager()})
	r = &SyncerReconciler{Client: cl}
	for range 2 {
		handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t, evictionCondition()), ResourceDel), nil)
	}
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].FailedMessage, "Error, exit 1; "+earlierPodPrefix+wantEviction())
	// A clean earlier pod's delete leaves it as it is.
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t), ResourceDel), nil)
	assert.Equal(t, getWorkloadPods(t, cl)[0].FailedMessage, "Error, exit 1; "+earlierPodPrefix+wantEviction())

	// The record's own pod's delete is applied.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "pod-uid", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)})
	r = &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t, evictionCondition()), ResourceDel), nil)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantEviction())
}

func TestSetEarlierDisruption(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{"", earlierPodPrefix + wantEviction()},
		{wantTaintManager(), wantTaintManager() + "; " + earlierPodPrefix + wantEviction()},
		{earlierPodPrefix + wantTaintManager(), earlierPodPrefix + wantEviction()},
		{earlierPodPrefix + wantTaintManager() + "; " + wantSemicolon(), wantSemicolon() + "; " + earlierPodPrefix + wantEviction()},
		{wantSemicolon() + "; " + earlierPodPrefix + wantTaintManager(), wantSemicolon() + "; " + earlierPodPrefix + wantEviction()},
	} {
		p := &v1.WorkloadPod{FailedMessage: tc.message}
		assert.Equal(t, setEarlierDisruption(p, wantEviction()), true, tc.message)
		assert.Equal(t, p.FailedMessage, tc.want, tc.message)
		own, earlier := podDisruptions(p.FailedMessage)
		assert.Equal(t, earlier, wantEviction(), tc.message)
		wantOwn, _ := podDisruptions(tc.message)
		assert.Equal(t, own, wantOwn, tc.message)
		assert.Equal(t, setEarlierDisruption(p, wantEviction()), false, tc.message)
	}
}

// The delete of a disrupted pod, handled after the controller recreated it
// under the same name and the replacement entered the informer cache, still
// records the disruption: as the earlier pod's on the replacement's record, or
// as its own on a record that still describes it. The replacement is neither
// stopped nor given the disruption as its own.
func TestReplacedPodsDeleteSeenWithReplacementCached(t *testing.T) {
	replacement := disruptedPodObject(t)
	replacement.SetUID("replacement-uid")
	assert.NilError(t, unstructured.SetNestedField(replacement.Object, secondStart.UTC().Format(time.RFC3339),
		"status", "startTime"))
	deleted := func() *resourceMessage {
		return eventMessage(t, disruptedPodObject(t, evictionCondition()), ResourceDel)
	}

	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "replacement-uid", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)})
	r := &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, deleted(), replacement)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	// A record written before records carried uids is the replacement's when
	// it started when the replacement did.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)})
	r = &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, deleted(), replacement)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())
	// And the deleted pod's otherwise: it is stopped with its own disruption.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(firstStart.Time)})
	r = &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, deleted(), replacement)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantEviction())

	// A record still of the deleted pod is stopped with its disruption, which
	// the replacement's record then carries as the earlier pod's.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "pod-uid", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(firstStart.Time)})
	r = &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, deleted(), replacement)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
	assert.Equal(t, pods[0].FailedMessage, wantEviction())
	later := samePod(corev1.PodRunning, &secondStart)
	later.UID = "replacement-uid"
	seePod(t, r, cl, later)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())

	// A clean earlier pod's delete leaves the replacement's record as it is.
	cl = disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "replacement-uid", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(secondStart.Time)})
	r = &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t), ResourceDel), replacement)
	pods = getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].Phase, corev1.PodRunning)
	assert.Equal(t, pods[0].FailedMessage, "")
}

// A record with no pod uid, as a Workload CRD that predates the field leaves
// every record, is not rewritten on each event of an unchanged pod.
func TestRecordWithoutUidIsNotRewrittenForIt(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Status.Phase = v1.WorkloadRunning
	w.Status.Pods = []v1.WorkloadPod{{PodId: "p1", Phase: corev1.PodRunning,
		StartTime: timeutil.FormatRFC3339(firstStart.Time)}}
	pod := samePod(corev1.PodRunning, &firstStart)
	pod.UID = "u1"
	r := &SyncerReconciler{}
	_, _, updated := r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, nil)
	assert.Equal(t, updated, false)
	// A record of another pod is rewritten.
	w.Status.Pods[0].PodUid = "u0"
	_, _, updated = r.updateWorkloadNodeAndPods(context.Background(), monkeyClientSets(), w, pod, nil)
	assert.Equal(t, updated, true)
	assert.Equal(t, w.Status.Pods[0].PodUid, "u1")
}

// A record seen to succeed clean is told from the pod by uid, and a
// disruption it carries from an earlier pod of the same name is not its own.
func TestSeenSucceededCleanTellsThePodByUid(t *testing.T) {
	start := timeutil.FormatRFC3339(firstStart.Time)
	pod := samePod(corev1.PodSucceeded, &firstStart)
	pod.UID = "u1"
	clean := &v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodSucceeded, StartTime: start,
		FailedMessage: earlierPodPrefix + wantEviction()}
	assert.Equal(t, seenSucceededClean(clean, pod), true)
	// Another pod of the same name, started in the same second.
	other := *clean
	other.PodUid = "u0"
	assert.Equal(t, seenSucceededClean(&other, pod), false)
	// The pod's own disruption.
	own := *clean
	own.FailedMessage = wantEviction()
	assert.Equal(t, seenSucceededClean(&own, pod), false)
	// A record with no uid is told by start time.
	legacy := *clean
	legacy.PodUid = ""
	assert.Equal(t, seenSucceededClean(&legacy, pod), true)
	legacy.StartTime = timeutil.FormatRFC3339(secondStart.Time)
	assert.Equal(t, seenSucceededClean(&legacy, pod), false)

	// The delete of a pod seen to succeed clean records no disruption on it,
	// though its record carries an earlier pod's.
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "pod-uid", Phase: corev1.PodSucceeded,
		StartTime: start, FailedMessage: earlierPodPrefix + wantTaintManager()})
	r := &SyncerReconciler{Client: cl}
	handlePodWithInformer(t, r, eventMessage(t, disruptedPodObject(t, evictionCondition()), ResourceDel), nil)
	own2, earlier := podDisruptions(getWorkloadPods(t, cl)[0].FailedMessage)
	assert.Equal(t, own2, "")
	assert.Equal(t, earlier, wantTaintManager())
}

// A later pod of the same name all of whose events but its delete were
// coalesced away: its delete is not taken for an earlier pod's, it replaces
// the record of the earlier pod, and a disruption that took it is its own.
func TestLaterPodsDeleteSupersedesTheRecord(t *testing.T) {
	later := func(conditions ...corev1.PodCondition) *resourceMessage {
		obj := disruptedPodObject(t, conditions...)
		assert.NilError(t, unstructured.SetNestedField(obj.Object, secondStart.UTC().Format(time.RFC3339),
			"status", "startTime"))
		return eventMessage(t, obj, ResourceDel)
	}
	start := timeutil.FormatRFC3339(firstStart.Time)
	laterStart := timeutil.FormatRFC3339(secondStart.Time)
	for _, tc := range []struct {
		record      v1.WorkloadPod
		wantMessage string
	}{
		// The earlier pod succeeded clean, on a node the later pod's delete
		// does not say it ran on.
		{v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodSucceeded, StartTime: start,
			AdminNodeName: "node-a", HostIp: "10.0.0.1", PodIp: "192.0.2.1", Rank: "0", ResourceId: 1,
			EndTime: start, Containers: []v1.Container{{Name: "main"}}}, wantEviction()},
		// A record written before records carried uids.
		{v1.WorkloadPod{PodId: "p1", Phase: corev1.PodSucceeded, StartTime: start}, wantEviction()},
		// The earlier pod's own disruption is kept as the earlier pod's.
		{v1.WorkloadPod{PodId: "p1", PodUid: "u1", Phase: corev1.PodPhase(v1.WorkloadStopped), StartTime: start,
			FailedMessage: wantTaintManager()}, earlierPodPrefix + wantTaintManager() + "; " + wantEviction()},
	} {
		cl := disruptionWorkload(t, tc.record)
		r := &SyncerReconciler{Client: cl}
		handlePodWithInformer(t, r, later(evictionCondition()), nil)
		pods := getWorkloadPods(t, cl)
		assert.Equal(t, pods[0].PodUid, "pod-uid")
		assert.Equal(t, pods[0].StartTime, laterStart)
		assert.Equal(t, pods[0].Phase, corev1.PodPhase(v1.WorkloadStopped))
		assert.Equal(t, pods[0].FailedMessage, tc.wantMessage)
		// Nothing only the earlier pod's events told is given to the later pod.
		assert.DeepEqual(t, pods[0], v1.WorkloadPod{PodId: "p1", PodUid: "pod-uid", ResourceId: tc.record.ResourceId,
			Phase: corev1.PodPhase(v1.WorkloadStopped), StartTime: laterStart, FailedMessage: tc.wantMessage})
	}

	// An earlier pod's late delete leaves the record as it is.
	cl := disruptionWorkload(t, v1.WorkloadPod{PodId: "p1", PodUid: "u2", Phase: corev1.PodSucceeded,
		StartTime: laterStart})
	r := &SyncerReconciler{Client: cl}
	obj := disruptedPodObject(t, evictionCondition())
	assert.NilError(t, unstructured.SetNestedField(obj.Object, firstStart.UTC().Format(time.RFC3339),
		"status", "startTime"))
	handlePodWithInformer(t, r, eventMessage(t, obj, ResourceDel), nil)
	pods := getWorkloadPods(t, cl)
	assert.Equal(t, pods[0].PodUid, "u2")
	assert.Equal(t, pods[0].Phase, corev1.PodSucceeded)
	assert.Equal(t, pods[0].FailedMessage, earlierPodPrefix+wantEviction())
}

// A delete's start time and a record's are in the same zone: the one the pod's
// own events give a record, this process's local zone.
func TestDeleteStartTimeMatchesRecordInAnyZone(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("UTC+8", 8*3600)
	t.Cleanup(func() { time.Local = saved })
	obj := disruptedPodObject(t)
	assert.NilError(t, unstructured.SetNestedField(obj.Object, "2026-01-02T03:05:00Z", "status", "startTime"))
	pod := convertPodFromUnstructured(obj)
	assert.Assert(t, pod != nil)
	assert.Equal(t, podStartTimeOf(obj), podStartTime(pod))
	assert.Equal(t, podStartTimeOf(obj), "2026-01-02T11:05:00")
}

// Attempts that started in the same second fail a success only by their own
// disruptions: one carried from an earlier pod of the same name is not.
func TestTiedAttemptsReadOnlyTheirOwnDisruption(t *testing.T) {
	carried := evictedRecord()
	carried.PodId = "p2"
	carried.FailedMessage = earlierPodPrefix + wantEviction()
	assertSucceeded(t, runObjectSucceeded(t, 1, []v1.WorkloadPod{evictedRecord(), carried}))
}

// Autopilot's group-job pools gate a Pod at admission and buy its node before
// kube-scheduler sees it: the Pod is SchedulingGated, never Unschedulable, and the
// only word on it is the autoscaler's Event. That wait has to reach the workload.
func TestExternalWaitingMessageForGatedPod(t *testing.T) {
	w := &v1.Workload{
		Status: v1.WorkloadStatus{
			ExternalExecution: &v1.WorkloadExternalExecution{
				PlacementMode: v1.ExternalPlacementKubeScheduler,
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "sb-1", Namespace: "vk"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type:    corev1.PodScheduled,
				Status:  corev1.ConditionFalse,
				Reason:  corev1.PodReasonSchedulingGated,
				Message: "Scheduling is blocked due to non-empty scheduling gates",
			}},
		},
	}
	base := externalUnschedulableMessage(w, pod)
	if base != externalWaitingScaleUpPrefix+" - Scheduling is blocked due to non-empty scheduling gates" {
		t.Fatalf("gated pod: got %q", base)
	}

	// The autoscaler's decision arrives as an Event and is carried on the message.
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "sb-1.1", Namespace: "vk"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "sb-1", Namespace: "vk"},
		Type:           corev1.EventTypeNormal,
		Reason:         "TriggeredScaleUp",
		Message:        "pod triggered scale-up: job 271406 queued in pool p-1",
		LastTimestamp:  metav1.NewTime(time.Date(2026, 11, 6, 18, 4, 59, 0, time.UTC)),
	}
	sets := &ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1",
		k8sfake.NewSimpleClientset(ev)))
	got := externalWaitingMessage(context.Background(), sets, w, pod)
	if !strings.HasSuffix(got, " - TriggeredScaleUp: pod triggered scale-up: job 271406 queued in pool p-1") {
		t.Fatalf("got %q", got)
	}

	// A gate that is not this wait's (other reasons on PodScheduled) is not reported.
	other := pod.DeepCopy()
	other.Status.Conditions[0].Reason = "SomethingElse"
	if externalUnschedulableMessage(w, other) != "" {
		t.Fatal("only Unschedulable and SchedulingGated are a wait for a node")
	}
}

// The autoscaler's decision stays on the message through the newer Events that
// follow it: the scheduler's repeated FailedScheduling, the autoscaler's own
// progress notes and unrelated warnings. Only a newer decision replaces it.
func TestExternalWaitingMessageKeepsScaleUpDecision(t *testing.T) {
	w := &v1.Workload{
		Status: v1.WorkloadStatus{
			ExternalExecution: &v1.WorkloadExternalExecution{
				PlacementMode: v1.ExternalPlacementKubeScheduler,
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ws"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available",
			}},
		},
	}
	at := func(sec int) metav1.Time {
		return metav1.NewTime(time.Date(2026, 11, 6, 18, 0, sec, 0, time.UTC))
	}
	event := func(name, typ, reason, msg string, ts metav1.Time) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "ws"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p1", Namespace: "ws"},
			Type:           typ, Reason: reason, Message: msg, LastTimestamp: ts,
		}
	}
	read := func(events ...*corev1.Event) string {
		objs := make([]runtime.Object, 0, len(events))
		for _, e := range events {
			objs = append(objs, e)
		}
		sets := &ClusterClientSets{}
		sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1",
			k8sfake.NewSimpleClientset(objs...)))
		return externalWaitingMessage(context.Background(), sets, w, pod)
	}

	triggered := event("e1", corev1.EventTypeNormal, "TriggeredScaleUp", "pod triggered scale-up", at(1))
	got := read(
		triggered,
		event("e2", corev1.EventTypeWarning, "FailedScheduling", "0/3 nodes are available", at(2)),
		event("e3", corev1.EventTypeNormal, "ScaleUpQueued", "the node is a job queued at the scheduler", at(3)),
		event("e4", corev1.EventTypeWarning, "PartitionToleranceTooShort", "raise tolerationSeconds", at(4)),
	)
	if !strings.HasSuffix(got, " - TriggeredScaleUp: pod triggered scale-up") {
		t.Fatalf("newer events must not hide the scale-up: got %q", got)
	}

	// A newer decision replaces it, and says why no node is coming.
	got = read(triggered,
		event("e5", corev1.EventTypeNormal, "NotTriggerScaleUp", "pod didn't trigger scale-up: NoHeadroom", at(5)))
	if !strings.HasSuffix(got, " - NotTriggerScaleUp: pod didn't trigger scale-up: NoHeadroom") {
		t.Fatalf("the newest decision must win: got %q", got)
	}

	// A decision about an earlier Pod of the same name is not this Pod's.
	recreated := pod.DeepCopy()
	recreated.UID = "uid-new"
	stale := event("e6", corev1.EventTypeNormal, "TriggeredScaleUp", "pod triggered scale-up", at(1))
	stale.InvolvedObject.UID = "uid-old"
	sets := &ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1",
		k8sfake.NewSimpleClientset(stale,
			event("e7", corev1.EventTypeWarning, "FailedScheduling", "0/3 nodes are available", at(2)))))
	got = externalWaitingMessage(context.Background(), sets, w, recreated)
	if !strings.HasSuffix(got, " - FailedScheduling: 0/3 nodes are available") {
		t.Fatalf("an earlier Pod's decision must not be reported: got %q", got)
	}

	// With no decision yet, the newest scheduling event is still reported.
	got = read(event("e2", corev1.EventTypeWarning, "FailedScheduling", "0/4 nodes are available: quota", at(2)))
	if !strings.HasSuffix(got, " - FailedScheduling: 0/4 nodes are available: quota") {
		t.Fatalf("got %q", got)
	}
}

// A pod bound to a node is no longer waiting for scale-up, even while it is still
// Pending (pulling, starting): the message is cleared then, not when it runs.
func TestClearScaleUpMessageOnceBound(t *testing.T) {
	waiting := func(pods ...v1.WorkloadPod) *v1.Workload {
		return &v1.Workload{
			Spec: v1.WorkloadSpec{Resources: []v1.WorkloadResource{{Replica: len(pods)}}},
			Status: v1.WorkloadStatus{
				Message: externalWaitingScaleUpPrefix + " - Scheduling is blocked due to non-empty scheduling gates" +
					" - TriggeredScaleUp: pod triggered scale-up",
				ExternalExecution: &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler},
				Pods:              pods,
			},
		}
	}
	pending := func(conds ...corev1.PodCondition) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p0", Namespace: "vk"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending, Conditions: conds},
		}
	}
	scheduled := corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}

	// Bound by nodeName, still Pending, its record without an admin node yet.
	byName := pending()
	byName.Spec.NodeName = "autopilot-node-1"
	w := waiting(v1.WorkloadPod{PodId: "p0", Phase: corev1.PodPending})
	if externalUnschedulableMessage(w, byName) != "" || !shouldClearExternalScaleUpMessage(w, byName) {
		t.Fatal("a pod bound by nodeName must clear the scale-up message")
	}
	// Bound by PodScheduled=True alone.
	if !shouldClearExternalScaleUpMessage(w, pending(scheduled)) {
		t.Fatal("a pod with PodScheduled=True must clear the scale-up message")
	}
	// Not bound yet: the message stays.
	if shouldClearExternalScaleUpMessage(w, pending()) {
		t.Fatal("an unbound pod must not clear the scale-up message")
	}
	// A sibling still waiting for a node keeps it, so the UI does not flicker.
	gang := waiting(
		v1.WorkloadPod{PodId: "p0", Phase: corev1.PodPending},
		v1.WorkloadPod{PodId: "p1", Phase: corev1.PodPending},
	)
	if shouldClearExternalScaleUpMessage(gang, byName) {
		t.Fatal("must not clear while a sibling still waits for a node")
	}
	gang.Status.Pods[1] = v1.WorkloadPod{PodId: "p1", Phase: corev1.PodPending, AdminNodeName: "n1", HostIp: "10.0.0.2"}
	if !shouldClearExternalScaleUpMessage(gang, byName) {
		t.Fatal("must clear once every sibling has a node")
	}
	// A sibling not recorded yet may still be waiting: with fewer records than replicas, keep it.
	partial := waiting(v1.WorkloadPod{PodId: "p0", Phase: corev1.PodPending})
	partial.Spec.Resources = []v1.WorkloadResource{{Replica: 2}}
	if shouldClearExternalScaleUpMessage(partial, byName) {
		t.Fatal("must not clear before every expected pod is recorded")
	}
	// Any other message is left alone.
	other := waiting(v1.WorkloadPod{PodId: "p0", Phase: corev1.PodPending})
	other.Status.Message = "In queue - insufficient resources"
	if shouldClearExternalScaleUpMessage(other, byName) {
		t.Fatal("only the scale-up wait message is cleared")
	}
}

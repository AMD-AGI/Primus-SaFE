/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

func stageLeft(t *testing.T, cluster, stage string) uint64 {
	t.Helper()
	h := jmmetrics.ExternalStageSeconds.WithLabelValues(cluster, "team-a", stage).(prometheus.Histogram)
	var pb dto.Metric
	assert.NilError(t, h.Write(&pb))
	return pb.GetHistogram().GetSampleCount()
}

// stagedPodWorkload is a dispatched workload on the external path with replicas pods.
func stagedPodWorkload(cluster string, replicas int, stage string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w-1",
		Labels: map[string]string{
			v1.ClusterIdLabel:           cluster,
			v1.WorkloadDispatchCntLabel: "1",
		},
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.Workspace = "team-a"
	w.Spec.Resources = []v1.WorkloadResource{{Replica: replicas}}
	w.Status.Phase = v1.WorkloadPending
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode:      v1.ExternalPlacementKubeScheduler,
		DispatchGeneration: 1,
	}
	if stage != "" {
		since := metav1.NewTime(time.Now().Add(-time.Second))
		w.Status.ExternalExecution.Stage = stage
		w.Status.ExternalExecution.StageSince = &since
	}
	return w
}

func waitingPod(name string, reason commonworkload.NodeProvisioningReason) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"}}
	pod.Status.Phase = corev1.PodPending
	if reason != "" {
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: commonworkload.NodeProvisioningConditionType, Status: corev1.ConditionFalse, Reason: string(reason),
		}}
	}
	return pod
}

func boundPod(name string, phase corev1.PodPhase) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a"}}
	pod.Spec.NodeName = "node-" + name
	pod.Status.Phase = phase
	pod.Status.HostIP = "192.0.2.1"
	return pod
}

func TestExternalStageByPod(t *testing.T) {
	waitingRecord := v1.WorkloadPod{PodId: "pod-2", Phase: corev1.PodPending}
	boundRecord := v1.WorkloadPod{PodId: "pod-2", Phase: corev1.PodPending, AdminNodeName: "node-pod-2"}
	runningRecord := v1.WorkloadPod{PodId: "pod-2", Phase: corev1.PodRunning, AdminNodeName: "node-pod-2"}
	cases := []struct {
		name       string
		replicas   int
		recorded   string
		recordedBy string
		records    []v1.WorkloadPod
		pod        *corev1.Pod
		ended      bool
		stage      string
		reason     string
	}{
		{name: "single pod queued at the site", replicas: 1, pod: waitingPod("pod-1", commonworkload.QueuedAtSite),
			stage: v1.ExternalStageWaitingNode, reason: "QueuedAtSite"},
		{name: "single pod whose node comes up", replicas: 1, pod: waitingPod("pod-1", commonworkload.NodeBootstrapping),
			stage: v1.ExternalStageWaitingNode, reason: "NodeBootstrapping"},
		{name: "single pod not told", replicas: 1, pod: waitingPod("pod-1", ""),
			stage: v1.ExternalStageWaitingNode},
		{name: "single pod bound", replicas: 1, pod: boundPod("pod-1", corev1.PodPending),
			stage: v1.ExternalStageStarting},
		{name: "single pod running", replicas: 1, pod: boundPod("pod-1", corev1.PodRunning),
			stage: v1.ExternalStageRunning},
		{name: "gang member bound while another waits keeps the recorded wait", replicas: 2,
			recorded: v1.ExternalStageWaitingNode, recordedBy: "AccountLimit",
			records: []v1.WorkloadPod{waitingRecord}, pod: boundPod("pod-1", corev1.PodPending),
			stage: v1.ExternalStageWaitingNode, reason: "AccountLimit"},
		{name: "gang member bound before the other is seen", replicas: 2,
			pod: boundPod("pod-1", corev1.PodPending), stage: v1.ExternalStageWaitingNode},
		{name: "gang member waits, its node comes up", replicas: 2, records: []v1.WorkloadPod{boundRecord},
			pod:   waitingPod("pod-1", commonworkload.NodeBootstrapping),
			stage: v1.ExternalStageWaitingNode, reason: "NodeBootstrapping"},
		{name: "gang all bound, one starting", replicas: 2, records: []v1.WorkloadPod{boundRecord},
			pod: boundPod("pod-1", corev1.PodRunning), stage: v1.ExternalStageStarting},
		{name: "gang all running", replicas: 2, records: []v1.WorkloadPod{runningRecord},
			pod: boundPod("pod-1", corev1.PodRunning), stage: v1.ExternalStageRunning},
		{name: "ended with a pod left", replicas: 1, pod: boundPod("pod-1", corev1.PodRunning), ended: true,
			stage: v1.ExternalStageReleasing},
	}
	for _, c := range cases {
		w := stagedPodWorkload("cluster-a", c.replicas, c.recorded)
		w.Status.ExternalExecution.StageReason = c.recordedBy
		if c.ended {
			w.Status.Phase = v1.WorkloadStopped
		}
		w.Status.Pods = append([]v1.WorkloadPod{{
			PodId: c.pod.Name, Phase: c.pod.Status.Phase, HostIp: c.pod.Status.HostIP,
			AdminNodeName: c.pod.Spec.NodeName,
		}}, c.records...)
		stage, reason := externalStageByPod(w, c.pod)
		assert.Equal(t, stage, c.stage, c.name)
		assert.Equal(t, reason, c.reason, c.name)
	}
}

func TestAdvanceExternalStageByPodSkips(t *testing.T) {
	pod := boundPod("pod-1", corev1.PodRunning)
	running := []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodRunning, AdminNodeName: "node-pod-1"}}

	native := stagedPodWorkload("cluster-a", 1, "")
	native.Status.ExternalExecution = nil
	native.Status.Pods = running
	_, ok := advanceExternalStageByPod(native, pod, &resourceMessage{})
	assert.Assert(t, !ok, "a workload not on the external path has no stage")

	claim := stagedPodWorkload("cluster-a", 1, "")
	claim.Status.ExternalExecution.PlacementMode = v1.ExternalPlacementClaim
	claim.Status.Pods = running
	_, ok = advanceExternalStageByPod(claim, pod, &resourceMessage{})
	assert.Assert(t, !ok)

	notDispatched := stagedPodWorkload("cluster-a", 1, v1.ExternalStageQueued)
	notDispatched.Annotations = nil
	notDispatched.Status.Pods = running
	_, ok = advanceExternalStageByPod(notDispatched, pod, &resourceMessage{})
	assert.Assert(t, !ok, "a pod of a workload back in the queue moves nothing")

	redispatched := stagedPodWorkload("cluster-a", 1, v1.ExternalStageWaitingNode)
	redispatched.Labels[v1.WorkloadDispatchCntLabel] = "2"
	redispatched.Status.Pods = running
	_, ok = advanceExternalStageByPod(redispatched, pod, &resourceMessage{dispatchCount: 1})
	assert.Assert(t, !ok, "a pod of an earlier dispatch moves nothing")

	// A late event of a pod still waiting does not move a running workload back.
	late := stagedPodWorkload("cluster-a", 1, v1.ExternalStageRunning)
	late.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodPending}}
	_, ok = advanceExternalStageByPod(late, waitingPod("pod-1", commonworkload.QueuedAtSite), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, !ok)
	assert.Equal(t, late.Status.ExternalExecution.Stage, v1.ExternalStageRunning)
}

func podObject(t *testing.T, pod *corev1.Pod) *unstructured.Unstructured {
	t.Helper()
	pod = pod.DeepCopy()
	pod.APIVersion, pod.Kind = "v1", "Pod"
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	assert.NilError(t, err)
	return &unstructured.Unstructured{Object: raw}
}

// A single pod's events move its workload through each stage once, written with the pod
// status, and a late event of an earlier stage moves nothing.
func TestUpdateAdminWorkloadByPodWritesStages(t *testing.T) {
	const cluster = "cluster-stage-pod"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := stagedPodWorkload(cluster, 1, v1.ExternalStageQueued)
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getAdminWorkloadAndSyncPod",
		func(_ *SyncerReconciler, ctx context.Context, _ *ClusterClientSets, _ *corev1.Pod, _ *resourceMessage) (*v1.Workload, error) {
			got := &v1.Workload{}
			return got, cl.Get(ctx, ctrlclient.ObjectKey{Name: "w-1"}, got)
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getK8sNode",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, name string) (*corev1.Node, error) {
			if name == "" {
				return &corev1.Node{}, nil
			}
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.NodeIdLabel: name}}}, nil
		})

	sets := clientSetsWith()
	step := func(pod *corev1.Pod, stage, reason string) {
		t.Helper()
		_, err := r.updateAdminWorkloadByPod(context.Background(), sets, podObject(t, pod),
			&resourceMessage{workloadId: "w-1", name: pod.Name, dispatchCount: 1})
		assert.NilError(t, err)
		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
		assert.Equal(t, got.Status.ExternalExecution.Stage, stage)
		assert.Equal(t, got.Status.ExternalExecution.StageReason, reason)
		assert.Equal(t, got.Status.ExternalExecution.PlacementMode, v1.ExternalPlacementKubeScheduler)
	}
	step(waitingPod("pod-1", commonworkload.QueuedAtSite), v1.ExternalStageWaitingNode, "QueuedAtSite")
	step(waitingPod("pod-1", commonworkload.AccountLimit), v1.ExternalStageWaitingNode, "AccountLimit")
	step(waitingPod("pod-1", commonworkload.NodeBootstrapping), v1.ExternalStageWaitingNode, "NodeBootstrapping")
	step(boundPod("pod-1", corev1.PodPending), v1.ExternalStageStarting, "")
	step(boundPod("pod-1", corev1.PodRunning), v1.ExternalStageRunning, "")
	step(waitingPod("pod-1", commonworkload.QueuedAtSite), v1.ExternalStageRunning, "")

	for _, stage := range []string{v1.ExternalStageQueued, v1.ExternalStageWaitingNode, v1.ExternalStageStarting} {
		assert.Equal(t, stageLeft(t, cluster, stage), uint64(1), stage)
	}
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageRunning), uint64(0))
}

// cachedPods makes the informer cache of the workload's pods hold n pods, or report that
// it cannot tell when n is negative.
func cachedPods(patches *gomonkey.Patches, n *int) {
	patches.ApplyFunc(listCachedWorkloadPods,
		func(_ context.Context, _ *ClusterClientSets, _ *v1.Workload) ([]runtime.Object, cache.GenericLister, bool) {
			if *n < 0 {
				return nil, nil, false
			}
			objs := make([]runtime.Object, *n)
			for i := range objs {
				pod := &unstructured.Unstructured{}
				pod.SetName("cached-pod-" + strconv.Itoa(i))
				objs[i] = pod
			}
			return objs, nil, true
		})
}

// An ended workload is releasing while its pods go, and its stage is removed once the
// last one is gone.
func TestRemovePodOfReleasesExternalStage(t *testing.T) {
	const cluster = "cluster-stage-release"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := stagedPodWorkload(cluster, 2, v1.ExternalStageRunning)
	w.Status.Phase = v1.WorkloadSucceeded
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "pod-1", Phase: corev1.PodRunning, AdminNodeName: "node-1"},
		{PodId: "pod-2", Phase: corev1.PodRunning, AdminNodeName: "node-2"},
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	remaining := -1
	cachedPods(patches, &remaining)
	stored := func() *v1.WorkloadExternalExecution {
		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
		return got.Status.ExternalExecution
	}
	remove := func(pod string) {
		t.Helper()
		assert.NilError(t, r.removeWorkloadPod(context.Background(), nil,
			&resourceMessage{workloadId: "w-1", name: pod, dispatchCount: 1}))
	}

	// The cache cannot tell which pods remain: nothing changes.
	remove("pod-1")
	assert.Equal(t, stored().Stage, v1.ExternalStageRunning)

	remaining = 2
	remove("pod-2")
	assert.Equal(t, stored().Stage, v1.ExternalStageReleasing)
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageRunning), uint64(1))

	// Both records are already stopped; the last pod's delete removes the stage alone.
	remaining = 0
	remove("pod-2")
	state := stored()
	assert.Equal(t, state.Stage, "")
	assert.Assert(t, state.StageSince == nil)
	assert.Equal(t, state.PlacementMode, v1.ExternalPlacementKubeScheduler)
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageReleasing), uint64(1))

	remove("pod-2")
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageReleasing), uint64(1))
}

// A pod that goes while its workload has not ended moves no stage, and a workload not on
// the external path gets none.
func TestRemovePodOfKeepsStageOfLiveWorkload(t *testing.T) {
	live := stagedPodWorkload("cluster-a", 1, v1.ExternalStageRunning)
	live.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodRunning, AdminNodeName: "node-1"}}
	native := stagedPodWorkload("cluster-a", 1, "")
	native.Name = "w-native"
	native.Status.Phase = v1.WorkloadSucceeded
	native.Status.ExternalExecution = nil
	native.Status.Pods = live.Status.Pods
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(live, native).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	remaining := 0
	cachedPods(patches, &remaining)

	for _, name := range []string{"w-1", "w-native"} {
		assert.NilError(t, r.removeWorkloadPod(context.Background(), nil,
			&resourceMessage{workloadId: name, name: "pod-1", dispatchCount: 1}))
	}
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
	assert.Equal(t, got.Status.ExternalExecution.Stage, v1.ExternalStageRunning)
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-native"}, got))
	assert.Assert(t, got.Status.ExternalExecution == nil)
}

// A pod whose recorded detail is already current, as after a status write that reached the
// DB but not the stored object, still moves the stage it was not written with.
func TestUpdateAdminWorkloadByPodRepairsStageOfCurrentDetail(t *testing.T) {
	const cluster = "cluster-stage-repair"
	defer jmmetrics.DeleteClusterSeries(cluster)
	pod := boundPod("pod-1", corev1.PodRunning)
	started := metav1.NewTime(time.Now().Add(-time.Minute))
	pod.Status.StartTime = &started
	w := stagedPodWorkload(cluster, 1, v1.ExternalStageStarting)
	w.Status.Pods = []v1.WorkloadPod{{
		PodId: "pod-1", Phase: corev1.PodRunning, AdminNodeName: pod.Spec.NodeName,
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
			return got, cl.Get(ctx, ctrlclient.ObjectKey{Name: "w-1"}, got)
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getK8sNode",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets, name string) (*corev1.Node, error) {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.NodeIdLabel: name}}}, nil
		})

	for i := 0; i < 2; i++ {
		_, err := r.updateAdminWorkloadByPod(context.Background(), clientSetsWith(), podObject(t, pod),
			&resourceMessage{workloadId: "w-1", name: pod.Name, dispatchCount: 1})
		assert.NilError(t, err)
	}
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
	assert.Equal(t, got.Status.ExternalExecution.Stage, v1.ExternalStageRunning)
	assert.Equal(t, len(got.Status.Pods), 1)
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageStarting), uint64(1))
}

// The delete of a pod of an ended gang whose records have all ended writes releasing while
// its other pods remain.
func TestRemovePodOfReleasesGangWithEndedRecords(t *testing.T) {
	const cluster = "cluster-stage-release-ended"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := stagedPodWorkload(cluster, 2, v1.ExternalStageRunning)
	w.Status.Phase = v1.WorkloadFailed
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "pod-1", Phase: corev1.PodFailed, AdminNodeName: "node-1"},
		{PodId: "pod-2", Phase: corev1.PodSucceeded, AdminNodeName: "node-2"},
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).
		WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	remaining := 1
	cachedPods(patches, &remaining)

	assert.NilError(t, r.removeWorkloadPod(context.Background(), nil,
		&resourceMessage{workloadId: "w-1", name: "pod-1", dispatchCount: 1}))
	got := &v1.Workload{}
	assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
	assert.Equal(t, got.Status.ExternalExecution.Stage, v1.ExternalStageReleasing)
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageRunning), uint64(1))
}

// The stage of a RayJob follows the pods of its cluster: its submitter is created only once
// the cluster is ready, so a cluster whose head and workers run is running without it, and
// a submitter waiting for a node later does not move the workload back.
func TestExternalStageOfRayJobFollowsClusterPods(t *testing.T) {
	const (
		head    = "w-1-raycluster-head-abcde"
		worker1 = "w-1-raycluster-worker-group-a"
		worker2 = "w-1-raycluster-worker-group-b"
	)
	w := stagedPodWorkload("cluster-a", 1, v1.ExternalStageStarting)
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.RayJobKind, Version: "v1"}
	w.Spec.Resources = []v1.WorkloadResource{{}, {Replica: 1}, {Replica: 2}}
	record := func(name string, phase corev1.PodPhase, node string) v1.WorkloadPod {
		return v1.WorkloadPod{PodId: name, Phase: phase, AdminNodeName: node}
	}

	w.Status.Pods = []v1.WorkloadPod{
		record(head, corev1.PodRunning, "node-1"),
		record(worker1, corev1.PodRunning, "node-2"),
		record(worker2, corev1.PodPending, "node-3"),
	}
	stage, _ := externalStageByPod(w, boundPod(worker2, corev1.PodPending))
	assert.Equal(t, stage, v1.ExternalStageStarting)

	w.Status.Pods[2] = record(worker2, corev1.PodRunning, "node-3")
	stage, _ = externalStageByPod(w, boundPod(worker2, corev1.PodRunning))
	assert.Equal(t, stage, v1.ExternalStageRunning, "a running cluster without its submitter yet")

	w.Status.Pods[1] = record(worker1, corev1.PodPending, "")
	stage, _ = externalStageByPod(w, waitingPod(worker1, commonworkload.QueuedAtSite))
	assert.Equal(t, stage, v1.ExternalStageWaitingNode)

	w.Status.Pods[1] = record(worker1, corev1.PodRunning, "node-2")
	w.Status.ExternalExecution.Stage = v1.ExternalStageRunning
	submitter := "w-1-submitter-xyz"
	w.Status.Pods = append(w.Status.Pods, record(submitter, corev1.PodPending, ""))
	_, ok := advanceExternalStageByPod(w, waitingPod(submitter, ""), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, !ok, "a submitter waiting for a node does not move a running RayJob back")
}

// A late event of a pod of an ended workload whose stage was already removed does not
// bring releasing back: only pod deletes, which read the pod cache, release a workload.
func TestAdvanceExternalStageByPodKeepsRemovedStageOfEndedWorkload(t *testing.T) {
	w := stagedPodWorkload("cluster-a", 1, "")
	w.Status.Phase = v1.WorkloadSucceeded
	w.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodSucceeded, AdminNodeName: "node-pod-1"}}
	_, ok := advanceExternalStageByPod(w, boundPod("pod-1", corev1.PodSucceeded), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, !ok)
	assert.Equal(t, w.Status.ExternalExecution.Stage, "")

	// While the stage is still recorded, an ended workload with a pod left is releasing.
	w = stagedPodWorkload("cluster-a", 1, v1.ExternalStageRunning)
	w.Status.Phase = v1.WorkloadSucceeded
	w.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodSucceeded, AdminNodeName: "node-pod-1"}}
	_, ok = advanceExternalStageByPod(w, boundPod("pod-1", corev1.PodSucceeded), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, ok)
	assert.Equal(t, w.Status.ExternalExecution.Stage, v1.ExternalStageReleasing)
}

// Pods of a gang waiting for different reasons do not move the recorded reason back and
// forth; a single pod's reason still follows the pod.
func TestExternalStageReasonOfGangIsKept(t *testing.T) {
	w := stagedPodWorkload("cluster-a", 2, v1.ExternalStageWaitingNode)
	w.Status.ExternalExecution.StageReason = "QueuedAtSite"
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "pod-1", Phase: corev1.PodPending},
		{PodId: "pod-2", Phase: corev1.PodPending},
	}
	for _, reason := range []commonworkload.NodeProvisioningReason{
		commonworkload.AccountLimit, commonworkload.NodeBootstrapping, commonworkload.QueuedAtSite} {
		_, ok := advanceExternalStageByPod(w, waitingPod("pod-2", reason), &resourceMessage{dispatchCount: 1})
		assert.Assert(t, !ok, "reason %s", reason)
		assert.Equal(t, w.Status.ExternalExecution.StageReason, "QueuedAtSite")
	}
	// The stage itself still moves forward once every pod has a node.
	w.Status.Pods[0] = v1.WorkloadPod{PodId: "pod-1", Phase: corev1.PodPending, AdminNodeName: "node-1"}
	w.Status.Pods[1] = v1.WorkloadPod{PodId: "pod-2", Phase: corev1.PodPending, AdminNodeName: "node-2"}
	_, ok := advanceExternalStageByPod(w, boundPod("pod-2", corev1.PodPending), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, ok)
	assert.Equal(t, w.Status.ExternalExecution.Stage, v1.ExternalStageStarting)

	single := stagedPodWorkload("cluster-a", 1, v1.ExternalStageWaitingNode)
	single.Status.ExternalExecution.StageReason = "QueuedAtSite"
	single.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodPending}}
	_, ok = advanceExternalStageByPod(single, waitingPod("pod-1", commonworkload.AccountLimit), &resourceMessage{dispatchCount: 1})
	assert.Assert(t, ok)
	assert.Equal(t, single.Status.ExternalExecution.StageReason, "AccountLimit")
}

// The stage follows the live pods: records of ended pods kept as history do not hold a
// workload in waiting_node, and a kind without a fixed number of pods follows the pods it
// has.
func TestExternalStageFollowsLivePods(t *testing.T) {
	w := stagedPodWorkload("cluster-a", 2, v1.ExternalStageStarting)
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"}
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: "pod-1", Phase: corev1.PodFailed, AdminNodeName: "node-1"},
		{PodId: "pod-2", Phase: corev1.PodRunning, AdminNodeName: "node-2"},
		{PodId: "pod-3", Phase: corev1.PodRunning, AdminNodeName: "node-3"},
	}
	stage, _ := externalStageByPod(w, boundPod("pod-3", corev1.PodRunning))
	assert.Equal(t, stage, v1.ExternalStageRunning, "a replaced pod's record is history")

	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.DeploymentKind} {
		scaled := stagedPodWorkload("cluster-a", 5, v1.ExternalStageStarting)
		scaled.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: kind, Version: "v1"}
		scaled.Status.Pods = []v1.WorkloadPod{
			{PodId: "pod-1", Phase: corev1.PodRunning, AdminNodeName: "node-1"},
			{PodId: "pod-2", Phase: corev1.PodRunning, AdminNodeName: "node-2"},
		}
		stage, _ = externalStageByPod(scaled, boundPod("pod-2", corev1.PodRunning))
		assert.Equal(t, stage, v1.ExternalStageRunning, kind)
	}
}

// The delete of the last pod of an ended workload removes its stage also when it takes an
// early return: a pod of an earlier run of the workload, or an earlier pod of a name whose
// replacement is recorded.
func TestRemovePodOfEarlyReturnsReleaseExternalStage(t *testing.T) {
	const cluster = "cluster-stage-release-early"
	defer jmmetrics.DeleteClusterSeries(cluster)
	for _, c := range []struct {
		name    string
		message resourceMessage
	}{
		{"earlier run", resourceMessage{workloadId: "w-1", name: "pod-1", dispatchCount: 1, workloadUid: "uid-earlier"}},
		{"earlier pod of the name", resourceMessage{workloadId: "w-1", name: "pod-1", dispatchCount: 1, uid: "pod-uid-earlier"}},
	} {
		w := stagedPodWorkload(cluster, 1, v1.ExternalStageReleasing)
		w.UID = "uid-current"
		w.Status.Phase = v1.WorkloadSucceeded
		w.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", PodUid: "pod-uid-current", Phase: corev1.PodSucceeded, AdminNodeName: "node-1"}}
		cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(w).
			WithStatusSubresource(&v1.Workload{}).Build()
		r := &SyncerReconciler{Client: cl}
		patches := gomonkey.NewPatches()
		remaining := 0
		cachedPods(patches, &remaining)

		message := c.message
		assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, &message), c.name)
		patches.Reset()
		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "w-1"}, got))
		assert.Equal(t, got.Status.ExternalExecution.Stage, "", c.name)
	}
	assert.Equal(t, stageLeft(t, cluster, v1.ExternalStageReleasing), uint64(2))
}

// A submitter waiting for a node does not hold back a RayJob whose cluster runs: neither
// as the pod of the event nor as another pod of the workload.
func TestExternalStageOfRayJobIgnoresWaitingSubmitter(t *testing.T) {
	const (
		head      = "w-1-raycluster-head-abcde"
		worker    = "w-1-raycluster-worker-group-a"
		submitter = "w-1-submitter-xyz"
	)
	w := stagedPodWorkload("cluster-a", 1, v1.ExternalStageStarting)
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.RayJobKind, Version: "v1"}
	w.Spec.Resources = []v1.WorkloadResource{{}, {Replica: 1}, {Replica: 1}}
	w.Status.Pods = []v1.WorkloadPod{
		{PodId: head, Phase: corev1.PodRunning, AdminNodeName: "node-1"},
		{PodId: worker, Phase: corev1.PodRunning, AdminNodeName: "node-2"},
		{PodId: submitter, Phase: corev1.PodPending},
	}
	stage, _ := externalStageByPod(w, boundPod(worker, corev1.PodRunning))
	assert.Equal(t, stage, v1.ExternalStageRunning, "event of a cluster pod")
	stage, _ = externalStageByPod(w, waitingPod(submitter, commonworkload.QueuedAtSite))
	assert.Equal(t, stage, v1.ExternalStageRunning, "event of the submitter")
}

// The pods of a Monarch mesh that do not carry the workload label yet still keep an ended
// Monarch job releasing.
func TestReleaseExternalStageSeesMonarchMeshPods(t *testing.T) {
	w := stagedPodWorkload("c1", 1, v1.ExternalStageRunning)
	w.Name = "mj"
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.MonarchJob}
	w.Status.Phase = v1.WorkloadSucceeded
	w.Status.Pods = []v1.WorkloadPod{{PodId: "mj-mesh-0-worker-0", Phase: corev1.PodSucceeded, AdminNodeName: "node-1"}}
	meshPod := podInCache("team-a", "mj-mesh-0-worker-0", "")
	meshPod.SetLabels(map[string]string{monarchMeshLabel: "mj-mesh-0"})
	clientSets := clientSetsWithPodCache(t, true, meshPod)
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyPrivateMethod(reflect.TypeOf(&SyncerReconciler{}), "getMonarchMesh",
		func(_ *SyncerReconciler, _ context.Context, _ *ClusterClientSets,
			name, namespace string) (*unstructured.Unstructured, error) {
			return podInCache(namespace, name, "mj"), nil
		})

	r := &SyncerReconciler{}
	_, staged := r.releaseExternalStage(context.Background(), clientSets, w)
	assert.Assert(t, staged)
	assert.Equal(t, w.Status.ExternalExecution.Stage, v1.ExternalStageReleasing)
}

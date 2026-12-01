/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apitypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

// testWorkspace returns a workspace, external when external is set.
func testWorkspace(name string, external bool) *v1.Workspace {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if external {
		ws.Labels = map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}
	}
	return ws
}

// disruptedWorkload returns a dispatched workload of kind in workspace with a
// running record of pod-1.
func disruptedWorkload(kind, workspace string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "workload-a",
		Annotations: map[string]string{v1.WorkloadDispatchedAnnotation: "true"},
	}}
	w.Spec.Workspace = workspace
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: kind}
	w.Spec.MaxRetry = 3
	w.Status.Pods = []v1.WorkloadPod{{PodId: "pod-1", Phase: corev1.PodRunning}}
	return w
}

func disruptionMessage(cluster, uid string) *resourceMessage {
	return &resourceMessage{
		cluster:    cluster,
		workloadId: "workload-a",
		name:       "pod-1",
		namespace:  "team-a",
		uid:        apitypes.UID(uid),
		podReason:  "Evicted",
		disruption: disruptionTargetPrefix + "EvictionByEvictionAPI (2026-01-01T00:00:00Z): evicted",
	}
}

// histogramCount returns the number of observations of one histogram series.
func histogramCount(t *testing.T, o prometheus.Observer) uint64 {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	assert.Assert(t, ok)
	var out dto.Metric
	assert.NilError(t, m.Write(&out))
	return out.GetHistogram().GetSampleCount()
}

// A pod is seen going on each of its deleting updates, on its delete, and on
// the retries of either; it is counted once whatever the workload kind, and
// the workload records what it recorded before.
func TestExternalDisruptionCountedOncePerPod(t *testing.T) {
	kinds := map[string]string{
		common.DeploymentKind:          "cluster-dis-app",
		common.CICDEphemeralRunnerKind: "cluster-dis-cicd",
		common.PytorchJobKind:          "cluster-dis-job",
	}
	for kind, cluster := range kinds {
		w := disruptedWorkload(kind, "team-a")
		cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
			WithObjects(w, testWorkspace("team-a", true)).WithStatusSubresource(&v1.Workload{}).Build()
		r := &SyncerReconciler{Client: cl}
		for i := 0; i < 3; i++ {
			assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, disruptionMessage(cluster, "uid-1")))
		}
		counter := jmmetrics.ExternalDisruptionTotal.WithLabelValues(cluster, "team-a", "Evicted", "EvictionByEvictionAPI")
		assert.Equal(t, testutil.ToFloat64(counter), 1.0, kind)

		// A later pod of the same name is another pod.
		assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, disruptionMessage(cluster, "uid-2")))
		assert.Equal(t, testutil.ToFloat64(counter), 2.0, kind)

		got := &v1.Workload{}
		assert.NilError(t, cl.Get(context.Background(), ctrlclient.ObjectKey{Name: "workload-a"}, got))
		if kind == common.PytorchJobKind {
			assert.Equal(t, len(got.Status.Pods), 1, kind)
			assert.Assert(t, got.Status.Pods[0].FailedMessage != "", kind)
		} else {
			assert.Equal(t, len(got.Status.Pods), 0, kind)
		}
	}
}

func TestExternalDisruptionSkipsNativeWorkspace(t *testing.T) {
	w := disruptedWorkload(common.DeploymentKind, "team-a")
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
		WithObjects(w, testWorkspace("team-a", false)).WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, disruptionMessage("cluster-native", "uid-1")))
	assert.Equal(t, dropSeries(jmmetrics.ExternalDisruptionTotal, prometheus.Labels{"cluster": "cluster-native"}), 0)
}

func TestExternalDisruptionSkipsPodWithoutReason(t *testing.T) {
	w := disruptedWorkload(common.DeploymentKind, "team-a")
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
		WithObjects(w, testWorkspace("team-a", true)).WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	msg := disruptionMessage("cluster-clean", "uid-1")
	msg.podReason, msg.disruption = "", ""
	assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, msg))
	assert.Equal(t, dropSeries(jmmetrics.ExternalDisruptionTotal, prometheus.Labels{"cluster": "cluster-clean"}), 0)
}

func TestExternalDisruptionBoundsLabels(t *testing.T) {
	w := disruptedWorkload(common.DeploymentKind, "team-a")
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
		WithObjects(w, testWorkspace("team-a", true)).WithStatusSubresource(&v1.Workload{}).Build()
	r := &SyncerReconciler{Client: cl}
	msg := disruptionMessage("cluster-bound", "uid-1")
	msg.podReason = "not a token"
	msg.disruption = ""
	assert.NilError(t, r.removeWorkloadPod(context.Background(), nil, msg))
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalDisruptionTotal.WithLabelValues(
		"cluster-bound", "team-a", jmmetrics.LabelValueOther, jmmetrics.LabelValueNone)), 1.0)
}

func TestExternalForceDeleteCountedOnce(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "team-a", UID: "uid-f"}}
	cs := k8sfake.NewSimpleClientset(pod)
	clientSets := &ClusterClientSets{
		name:              "cluster-force",
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), "cluster-force", cs),
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(testWorkspace("team-a", true)).Build()
	r := &SyncerReconciler{Client: cl}

	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	obj.SetName("pod-1")
	obj.SetNamespace("team-a")
	obj.SetUID("uid-f")
	old := metav1.NewTime(time.Now().Add(-time.Duration(ForceDeleteDelaySeconds+60) * time.Second))
	obj.SetDeletionTimestamp(&old)

	_, err := r.deletePod(context.Background(), obj, nil, clientSets)
	assert.NilError(t, err)
	// The pod is still there, as a finalizer would keep it: the next event
	// force-deletes it again, and it is still one pod.
	_, err = cs.CoreV1().Pods("team-a").Create(context.Background(), pod, metav1.CreateOptions{})
	assert.NilError(t, err)
	_, err = r.deletePod(context.Background(), obj, nil, clientSets)
	assert.NilError(t, err)
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalPodForceDeleteTotal.WithLabelValues("cluster-force")), 1.0)

	// An absent pod is not force-deleted and not counted.
	obj.SetUID("uid-g")
	_, err = r.deletePod(context.Background(), obj, nil, clientSets)
	assert.NilError(t, err)
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalPodForceDeleteTotal.WithLabelValues("cluster-force")), 1.0)
}

func TestExternalPodDeleteObservedOnce(t *testing.T) {
	cl := ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).
		WithObjects(testWorkspace("team-a", true), testWorkspace("team-b", false)).Build()
	r := &SyncerReconciler{Client: cl}
	msg := &resourceMessage{
		cluster:           "cluster-gone",
		name:              "pod-1",
		namespace:         "team-a",
		uid:               "uid-d",
		action:            ResourceDel,
		deleteRequestedAt: time.Now().Add(-45 * time.Second),
	}
	for i := 0; i < 2; i++ {
		_, err := r.deletePod(context.Background(), nil, msg, nil)
		assert.NilError(t, err)
	}
	assert.Equal(t, histogramCount(t, jmmetrics.ExternalPodDeleteSeconds.WithLabelValues("cluster-gone")), uint64(1))

	// A pod of a native workspace, or one whose deletion time is unknown, is not observed.
	native := *msg
	native.cluster, native.namespace, native.uid = "cluster-gone-native", "team-b", "uid-n"
	unknown := *msg
	unknown.cluster, unknown.uid, unknown.deleteRequestedAt = "cluster-gone-unknown", "uid-u", time.Time{}
	for _, m := range []*resourceMessage{&native, &unknown} {
		_, err := r.deletePod(context.Background(), nil, m, nil)
		assert.NilError(t, err)
		assert.Equal(t, dropSeries(jmmetrics.ExternalPodDeleteSeconds, prometheus.Labels{"cluster": m.cluster}), 0)
	}
}

func TestHandleResourceReadsPodReasonAndDeleteRequest(t *testing.T) {
	var captured *resourceMessage
	c := &ClusterClientSets{
		name:    "cluster-a",
		handler: ResourceHandler(func(m *resourceMessage) { captured = m }),
	}
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{"reason": "Evicted", "phase": "Failed"},
	}}
	u.SetKind(common.PodKind)
	u.SetName("pod-1")
	u.SetNamespace("team-a")
	u.SetLabels(map[string]string{v1.WorkloadIdLabel: "workload-a"})
	deadline := metav1.NewTime(time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC))
	grace := int64(30)
	u.SetDeletionTimestamp(&deadline)
	u.SetDeletionGracePeriodSeconds(&grace)

	c.handleResource(context.Background(), u, u, ResourceDel)
	assert.Assert(t, captured != nil)
	assert.Equal(t, captured.podReason, "Evicted")
	assert.Assert(t, captured.deleteRequestedAt.Equal(time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)))
}

func TestDisruptionCause(t *testing.T) {
	assert.Equal(t, disruptionCause(""), "")
	assert.Equal(t, disruptionCause("container exited"), "")
	assert.Equal(t, disruptionCause(disruptionTargetPrefix+"PreemptionByScheduler (2026-01-01T00:00:00Z): msg"),
		"PreemptionByScheduler")
	assert.Equal(t, disruptionCause(disruptionTargetPrefix+"DeletionByTaintManager: msg"), "DeletionByTaintManager")
	c := &corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet"}
	assert.Equal(t, disruptionCause(formatDisruptionTarget(c)), "TerminationByKubelet")
}

func TestPodDeleteRequestedAtUnset(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	assert.Assert(t, podDeleteRequestedAt(u).IsZero())
}

func TestPodCountSetForgetsExpiredEntries(t *testing.T) {
	var s podCountSet
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	assert.Assert(t, s.first("pod-1", t0))
	assert.Assert(t, !s.first("pod-1", t0.Add(time.Minute)))
	// An insert after the retention drops what expired.
	assert.Assert(t, s.first("pod-2", t0.Add(2*podCountRetention)))
	assert.Assert(t, s.first("pod-1", t0.Add(2*podCountRetention)))
}

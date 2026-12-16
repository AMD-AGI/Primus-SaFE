/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func externalWorkspace(name, cluster string, external bool) *v1.Workspace {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	ws.Spec.Cluster = cluster
	if external {
		ws.Labels = map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}
	}
	return ws
}

func stagedWorkload(name, workspace, stage, reason string, phase v1.WorkloadPhase) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: name}}
	w.Spec.Workspace = workspace
	w.Status.Phase = phase
	if stage != "" || reason != "" {
		w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
			PlacementMode: v1.ExternalPlacementKubeScheduler,
			Stage:         stage,
			StageReason:   reason,
		}
	}
	return w
}

func collectorClient(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	return b.Build()
}

// collected returns the values of safe_external_workloads by
// cluster/workspace/stage/reason.
func collected(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 256)
	go func() { c.Collect(ch); close(ch) }()
	out := map[string]float64{}
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		labels := map[string]string{}
		for _, l := range pb.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		key := labels["cluster"] + "/" + labels["workspace"] + "/" + labels["stage"] + "/" + labels["reason"]
		out[key] = pb.GetGauge().GetValue()
	}
	return out
}

func closedChannel() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

func TestExternalWorkloadsCollectorCountsByStageAndReason(t *testing.T) {
	now := metav1.Now()
	deleting := stagedWorkload("w-deleting", "team-a", v1.ExternalStageReleasing, "", v1.WorkloadRunning)
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test/keep"}
	cli := collectorClient(t, nil,
		externalWorkspace("team-a", "cluster-a", true),
		externalWorkspace("team-b", "cluster-a", false),
		// A queued workload written before its queue reason was recorded reads as Other,
		// as does a reason that is not a queue reason.
		stagedWorkload("w-queued", "team-a", v1.ExternalStageQueued, "", v1.WorkloadPending),
		stagedWorkload("w-queued-site", "team-a", v1.ExternalStageQueued, "QueuedAtSite", v1.WorkloadPending),
		stagedWorkload("w-queued-quota", "team-a", v1.ExternalStageQueued, QueueReasonUserQuota, v1.WorkloadPending),
		stagedWorkload("w-site-1", "team-a", v1.ExternalStageWaitingNode, "QueuedAtSite", v1.WorkloadPending),
		stagedWorkload("w-site-2", "team-a", v1.ExternalStageWaitingNode, "QueuedAtSite", v1.WorkloadPending),
		stagedWorkload("w-untold", "team-a", v1.ExternalStageWaitingNode, "", v1.WorkloadPending),
		stagedWorkload("w-boot", "team-a", v1.ExternalStageWaitingNode, "NodeBootstrapping", v1.WorkloadPending),
		stagedWorkload("w-running", "team-a", v1.ExternalStageRunning, "", v1.WorkloadRunning),
		// An object written before stages were recorded.
		stagedWorkload("w-old", "team-a", "", "", v1.WorkloadRunning),
		stagedWorkload("w-bad", "team-a", "not-a-stage", "", v1.WorkloadRunning),
		// An ended workload counts only while it is releasing.
		stagedWorkload("w-releasing", "team-a", v1.ExternalStageReleasing, "", v1.WorkloadSucceeded),
		stagedWorkload("w-done", "team-a", v1.ExternalStageRunning, "", v1.WorkloadFailed),
		deleting,
		// A workload outside an external workspace has no series.
		stagedWorkload("w-native", "team-b", v1.ExternalStageRunning, "", v1.WorkloadRunning),
	)
	got := collected(t, NewExternalWorkloadsCollector(cli, closedChannel()))

	want := map[string]float64{
		"cluster-a/team-a/queued/none":                    0,
		"cluster-a/team-a/queued/Other":                   2,
		"cluster-a/team-a/queued/UserQuota":               1,
		"cluster-a/team-a/provisioning/none":              0,
		"cluster-a/team-a/waiting_node/none":              1,
		"cluster-a/team-a/waiting_node/QueuedAtSite":      2,
		"cluster-a/team-a/waiting_node/NodeBootstrapping": 1,
		"cluster-a/team-a/starting/none":                  0,
		"cluster-a/team-a/running/none":                   1,
		"cluster-a/team-a/releasing/none":                 2,
		"cluster-a/team-a/unknown/none":                   2,
	}
	if len(got) != len(want) {
		t.Errorf("series = %v, want %v", got, want)
	}
	for key, v := range want {
		if got[key] != v {
			t.Errorf("%s = %v, want %v", key, got[key], v)
		}
	}
}

// A workload that is deleted, or whose workspace is no longer external, leaves no
// series on the next scrape.
func TestExternalWorkloadsCollectorDropsGoneWorkloads(t *testing.T) {
	ws := externalWorkspace("team-a", "cluster-a", true)
	w := stagedWorkload("w-1", "team-a", v1.ExternalStageStarting, "", v1.WorkloadPending)
	cli := collectorClient(t, nil, ws, w)
	c := NewExternalWorkloadsCollector(cli, nil)
	if got := collected(t, c)["cluster-a/team-a/starting/none"]; got != 1 {
		t.Fatalf("starting = %v, want 1", got)
	}

	if err := cli.Delete(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	if got := collected(t, c)["cluster-a/team-a/starting/none"]; got != 0 {
		t.Fatalf("starting after delete = %v, want 0", got)
	}

	ws.Labels = nil
	if err := cli.Update(t.Context(), ws); err != nil {
		t.Fatal(err)
	}
	if got := collected(t, c); len(got) != 0 {
		t.Fatalf("series of a workspace no longer external: %v", got)
	}
}

func TestExternalWorkloadsCollectorReportsOnlyWhenElected(t *testing.T) {
	cli := collectorClient(t, nil, externalWorkspace("team-a", "cluster-a", true))
	elected := make(chan struct{})
	c := NewExternalWorkloadsCollector(cli, elected)
	if got := collected(t, c); len(got) != 0 {
		t.Fatalf("a replica that is not the leader reported %v", got)
	}
	close(elected)
	if got := collected(t, c); len(got) != len(stageLabels) {
		t.Fatalf("series of the leader = %d, want %d", len(got), len(stageLabels))
	}
}

func TestExternalWorkloadsCollectorReportsNothingOnListError(t *testing.T) {
	cli := collectorClient(t, &interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return errors.New("cache unavailable")
		},
	})
	if got := collected(t, NewExternalWorkloadsCollector(cli, nil)); len(got) != 0 {
		t.Fatalf("series after a failed read: %v", got)
	}
}

func TestExternalWorkloadsCollectorBoundsReason(t *testing.T) {
	cli := collectorClient(t, nil,
		externalWorkspace("team-a", "cluster-a", true),
		stagedWorkload("w-1", "team-a", v1.ExternalStageWaitingNode, "not a token", v1.WorkloadPending))
	got := collected(t, NewExternalWorkloadsCollector(cli, nil))
	if got["cluster-a/team-a/waiting_node/"+LabelValueOther] != 1 {
		t.Fatalf("a reason that is not a token is not folded: %v", got)
	}
}

func TestExternalWorkloadsCollectorQueuedTakesNoBoundedSlot(t *testing.T) {
	seen := func() int {
		stageReasonLabel.mu.Lock()
		defer stageReasonLabel.mu.Unlock()
		return len(stageReasonLabel.seen)
	}
	before := seen()
	cli := collectorClient(t, nil,
		externalWorkspace("team-a", "cluster-a", true),
		stagedWorkload("w-1", "team-a", v1.ExternalStageQueued, QueueReasonUserQuota, v1.WorkloadPending),
		stagedWorkload("w-2", "team-a", v1.ExternalStageQueued, "NotAQueueReasonToken", v1.WorkloadPending))
	got := collected(t, NewExternalWorkloadsCollector(cli, nil))
	if got["cluster-a/team-a/queued/"+QueueReasonUserQuota] != 1 || got["cluster-a/team-a/queued/"+QueueReasonOther] != 1 {
		t.Fatalf("queued workloads are not labelled by queue reason: %v", got)
	}
	if after := seen(); after != before {
		t.Fatalf("queued workloads took %d slots of the bounded stage reason label", after-before)
	}
}

func TestObserveExternalStageBoundsStage(t *testing.T) {
	const cluster = "cluster-stage"
	ObserveExternalStage(cluster, "team-a", "pod-1", time.Minute)
	ObserveExternalStage(cluster, "team-a", v1.ExternalStageQueued, -time.Second)
	if n := ExternalStageSeconds.DeletePartialMatch(prometheus.Labels{"cluster": cluster, "stage": "pod-1"}); n != 0 {
		t.Fatalf("a stage outside the enumeration was recorded")
	}
	h := ExternalStageSeconds.WithLabelValues(cluster, "team-a", v1.ExternalStageQueued).(prometheus.Histogram)
	var pb dto.Metric
	if err := h.Write(&pb); err != nil {
		t.Fatal(err)
	}
	if pb.GetHistogram().GetSampleCount() != 1 || pb.GetHistogram().GetSampleSum() != 0 {
		t.Fatalf("queued = %v, want one observation of 0", pb.GetHistogram())
	}
	DeleteClusterSeries(cluster)
}

func TestIncExternalProvisioningBoundsResult(t *testing.T) {
	const cluster = "cluster-provisioning"
	IncExternalProvisioning(cluster, "team-a", "")
	IncExternalProvisioning(cluster, "team-a", "Provisioned=True")
	IncExternalProvisioning(cluster, "team-a", ProvisioningFailed)
	if n := ExternalProvisioningTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster, "result": ProvisioningFailed}); n != 1 {
		t.Fatalf("failed series = %d, want 1", n)
	}
	if n := ExternalProvisioningTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster}); n != 0 {
		t.Fatalf("results outside the enumeration were counted: %d", n)
	}
}

// A workspace that is no longer external, or a cluster that is removed, loses its
// stage and provisioning series.
func TestDeleteSeriesRemovesStageAndProvisioning(t *testing.T) {
	const cluster = "cluster-stage-gone"
	ObserveExternalStage(cluster, "team-a", v1.ExternalStageRunning, time.Minute)
	ObserveExternalStage(cluster, "team-b", v1.ExternalStageRunning, time.Minute)
	IncExternalProvisioning(cluster, "team-a", ProvisioningProvisioned)
	IncExternalProvisioning(cluster, "team-b", ProvisioningProvisioned)

	DeleteExternalWorkspaceSeries(cluster, "team-a")
	ws := prometheus.Labels{"cluster": cluster, "workspace": "team-a"}
	if n := ExternalStageSeconds.DeletePartialMatch(ws); n != 0 {
		t.Fatalf("stage series of the workspace left: %d", n)
	}
	if n := ExternalProvisioningTotal.DeletePartialMatch(ws); n != 0 {
		t.Fatalf("provisioning series of the workspace left: %d", n)
	}
	if got := testutil.ToFloat64(ExternalProvisioningTotal.WithLabelValues(cluster, "team-b", ProvisioningProvisioned)); got != 1 {
		t.Fatalf("the other workspace lost its count: %v", got)
	}

	DeleteClusterSeries(cluster)
	labels := prometheus.Labels{"cluster": cluster}
	if n := ExternalStageSeconds.DeletePartialMatch(labels) + ExternalProvisioningTotal.DeletePartialMatch(labels); n != 0 {
		t.Fatalf("series of the removed cluster left: %d", n)
	}
}

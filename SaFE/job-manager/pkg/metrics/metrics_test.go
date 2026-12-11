/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestMetricsRegisteredAndUsable(t *testing.T) {
	// Exercise every metric so the WithLabelValues paths and registration are covered.
	ScheduleCycleDuration.Observe(0.1)
	SchedulerUnschedulableTotal.WithLabelValues(ReasonInsufficient).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonDependency).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonCronjob).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonSource).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonUserQuota).Inc()
	SchedulerScheduledTotal.WithLabelValues("dev").Inc()
	SchedulerQueueDepth.WithLabelValues("dev").Set(3)
	SetSchedulerQueue("dev", map[string]int{QueueReasonQueuedBehind: 3})
	SchedulerPreemptionsTotal.WithLabelValues("dev").Inc()
	DispatchTotal.WithLabelValues("c1", "success").Inc()
	DispatchTotal.WithLabelValues("c1", "error").Inc()
	DispatchDuration.Observe(0.2)
	WorkloadPhaseTotal.WithLabelValues("Running").Inc()
	WorkloadRescheduleTotal.Inc()
	LowUtilDetectedTotal.WithLabelValues("c1", "ws1").Inc()
	LowUtilStoppedTotal.WithLabelValues("c1", "ws1").Inc()
	LowUtilSkippedNoDataTotal.WithLabelValues("c1", "ws1").Inc()
	LowUtilEvaluatedTotal.WithLabelValues("c1", "ws1", "cluster.kind").Inc()
	LowUtilClusterSkippedTotal.WithLabelValues("c1", "unsupported").Inc()
	SetClusterClient("c1", "https://apiserver.c1.example:6443", true)
	IncClusterWatchError("c1", "pods")
	SetClusterInformerLastEvent("c1", "pods", time.Now())
	IncExternalDisruption("c1", "dev", "Evicted", "")
	ObserveExternalPodDelete("c1", -time.Second)
	IncExternalPodForceDelete("c1")
	SetExternalClusterReport("c1", NewExternalClusterReport(map[string]struct{}{"dev": {}}), time.Now())
	IncExternalReconcileFailure("c1", StageRecords, ReasonTimeout)
	IncExternalReconcileFailure("c1", "unknown", "unknown")
	ObserveExternalStage("c1", "dev", "queued", time.Minute)
	IncExternalProvisioning("c1", "dev", ProvisioningProvisioned)
	if got := testutil.ToFloat64(ExternalReconcileFailuresTotal.WithLabelValues("c1", StageDataplane, ReasonError)); got < 1 {
		t.Errorf("a failure outside the enumerations = %v, want counted as dataplane/error", got)
	}

	names := map[string]bool{
		"safe_scheduler_schedule_cycle_duration_seconds":         false,
		"safe_scheduler_unschedulable_total":                     false,
		"safe_scheduler_scheduled_total":                         false,
		"safe_scheduler_queue_depth":                             false,
		"safe_scheduler_queued_workloads":                        false,
		"safe_scheduler_preemptions_total":                       false,
		"safe_dispatcher_dispatch_total":                         false,
		"safe_dispatch_duration_seconds":                         false,
		"safe_workload_phase_total":                              false,
		"safe_workload_reschedule_total":                         false,
		"safe_low_util_detected_total":                           false,
		"safe_low_util_stopped_total":                            false,
		"safe_low_util_skipped_no_data_total":                    false,
		"safe_low_util_evaluated_total":                          false,
		"safe_low_util_cluster_skipped_total":                    false,
		"safe_cluster_client_info":                               false,
		"safe_cluster_client_valid":                              false,
		"safe_cluster_watch_errors_total":                        false,
		"safe_cluster_informer_last_event_timestamp_seconds":     false,
		"safe_external_disruption_total":                         false,
		"safe_external_pod_delete_seconds":                       false,
		"safe_external_pod_force_delete_total":                   false,
		"safe_external_reconcile_last_success_timestamp_seconds": false,
		"safe_external_reconcile_failures_total":                 false,
		"safe_external_reconcile_list_unavailable":               false,
		"safe_external_dataplane_pods":                           false,
		"safe_external_pod_state_mismatch":                       false,
		"safe_external_orphans":                                  false,
		"safe_external_budget_gpu":                               false,
		"safe_external_idle_nodes":                               false,
		"safe_external_node_idle_oldest_seconds":                 false,
		"safe_external_stage_seconds":                            false,
		"safe_external_provisioning_total":                       false,
		"safe_external_workloads_lease_shortfall":                false,
		"safe_external_workloads_timeout_while_waiting":          false,
	}
	mfs, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if _, ok := names[mf.GetName()]; ok {
			names[mf.GetName()] = true
		}
	}
	for n, seen := range names {
		if !seen {
			t.Errorf("metric %s not registered on controller-runtime registry", n)
		}
	}
}

// The shortfall reads zero when the node list cannot be read, so its help must
// point at the gauge that says so.
func TestLeaseShortfallHelpNamesNodeListGauge(t *testing.T) {
	ch := make(chan *prometheus.Desc, 1)
	ExternalWorkloadsLeaseShortfall.Describe(ch)
	if desc := (<-ch).String(); !strings.Contains(desc, "safe_external_reconcile_list_unavailable") ||
		!strings.Contains(desc, ListNodes) {
		t.Fatalf("help of the lease shortfall does not name the node list gauge: %s", desc)
	}
}

func TestQueueReasonLabel(t *testing.T) {
	for _, reason := range QueueReasons {
		if got := QueueReasonLabel(reason); got != reason {
			t.Errorf("QueueReasonLabel(%q) = %q", reason, got)
		}
	}
	for _, v := range []string{"", "QueuedAtSite", "In queue - insufficient resources"} {
		if got := QueueReasonLabel(v); got != QueueReasonOther {
			t.Errorf("QueueReasonLabel(%q) = %q, want %q", v, got, QueueReasonOther)
		}
	}
}

// Every queue reason of a workspace is set on each call, so a reason that cleared reads
// zero; the depth is the sum. Removing the workspace removes all its series.
func TestSetSchedulerQueue(t *testing.T) {
	const ws = "workspace-queue"
	queued := func(reason string) float64 {
		return testutil.ToFloat64(SchedulerQueuedWorkloads.WithLabelValues(ws, reason))
	}
	SetSchedulerQueue(ws, map[string]int{QueueReasonUserQuota: 2, QueueReasonQueuedBehind: 1, "not-a-reason": 1})
	if got := testutil.CollectAndCount(SchedulerQueuedWorkloads); got < len(QueueReasons) {
		t.Fatalf("series = %d, want at least %d", got, len(QueueReasons))
	}
	for reason, want := range map[string]float64{
		QueueReasonUserQuota: 2, QueueReasonQueuedBehind: 1, QueueReasonOther: 1, QueueReasonDependency: 0,
	} {
		if got := queued(reason); got != want {
			t.Errorf("%s = %v, want %v", reason, got, want)
		}
	}
	if got := testutil.ToFloat64(SchedulerQueueDepth.WithLabelValues(ws)); got != 4 {
		t.Errorf("depth = %v, want 4", got)
	}

	SetSchedulerQueue(ws, map[string]int{QueueReasonQueuedBehind: 1})
	if got := queued(QueueReasonUserQuota); got != 0 {
		t.Errorf("a reason that cleared = %v, want 0", got)
	}
	SetSchedulerQueue(ws, nil)
	for _, reason := range QueueReasons {
		if got := queued(reason); got != 0 {
			t.Errorf("%s of an empty queue = %v, want 0", reason, got)
		}
	}
	if got := testutil.ToFloat64(SchedulerQueueDepth.WithLabelValues(ws)); got != 0 {
		t.Errorf("depth of an empty queue = %v, want 0", got)
	}

	SetSchedulerQueue("workspace-other", map[string]int{QueueReasonDependency: 1})
	defer DeleteSchedulerWorkspaceSeries("workspace-other")
	DeleteSchedulerWorkspaceSeries(ws)
	if n := SchedulerQueuedWorkloads.DeletePartialMatch(prometheus.Labels{"workspace": ws}); n != 0 {
		t.Fatalf("queued series of the workspace left: %d", n)
	}
	if SchedulerQueueDepth.DeleteLabelValues(ws) {
		t.Fatal("depth series of the workspace left")
	}
	if got := testutil.ToFloat64(SchedulerQueuedWorkloads.WithLabelValues("workspace-other", QueueReasonDependency)); got != 1 {
		t.Fatalf("the other workspace lost its count: %v", got)
	}
}

func TestBoundedLabel(t *testing.T) {
	b := newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 3)
	cases := []struct{ in, want string }{
		{"", LabelValueNone},
		{"Evicted", "Evicted"},
		{"has space", LabelValueOther},
		{"Pod-1", LabelValueOther},
		{"A" + strings.Repeat("a", 63), LabelValueOther},
		{"ReasonB", "ReasonB"},
		{"ReasonC", "ReasonC"},
		// The limit is reached: a new value is folded, one seen before is kept.
		{"ReasonD", LabelValueOther},
		{"Evicted", "Evicted"},
	}
	for _, c := range cases {
		if got := b.value(c.in); got != c.want {
			t.Errorf("value(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if !b.admitted("ReasonB") || b.admitted("ReasonD") || b.admitted("ReasonE") {
		t.Errorf("admitted reports values not admitted")
	}
}

// Removing the series of an informer admits no label value, and leaves the
// shared "other" series of the resources folded into it.
func TestDeleteClusterResourceSeriesAdmitsNothing(t *testing.T) {
	before := len(resourceLabel.seen)
	DeleteClusterResourceSeries("cluster-res", "never-watched")
	if got := len(resourceLabel.seen); got != before {
		t.Fatalf("delete admitted a label value: %d values, want %d", got, before)
	}
	other := ClusterWatchErrorsTotal.WithLabelValues("cluster-res", LabelValueOther)
	start := testutil.ToFloat64(other)
	IncClusterWatchError("cluster-res", "Not A Resource")
	IncClusterWatchError("cluster-res", "Not Another")
	DeleteClusterResourceSeries("cluster-res", "Not A Resource")
	if got := testutil.ToFloat64(ClusterWatchErrorsTotal.WithLabelValues("cluster-res", LabelValueOther)); got != start+2 {
		t.Fatalf("shared series = %v, want %v", got, start+2)
	}
	IncClusterWatchError("cluster-res", "pods")
	DeleteClusterResourceSeries("cluster-res", "pods")
	if n := ClusterWatchErrorsTotal.DeletePartialMatch(prometheus.Labels{"cluster": "cluster-res", "resource": "pods"}); n != 0 {
		t.Fatalf("series of the informer left: %d", n)
	}
}

// A workspace that is no longer external loses its disruption counts too; the
// other workspaces of the cluster keep theirs.
func TestDeleteExternalWorkspaceSeriesRemovesDisruptions(t *testing.T) {
	const cluster = "cluster-ws-gone"
	IncExternalDisruption(cluster, "team-a", "Evicted", "PreemptionByScheduler")
	IncExternalDisruption(cluster, "team-b", "Evicted", "PreemptionByScheduler")
	DeleteExternalWorkspaceSeries(cluster, "team-a")
	if n := ExternalDisruptionTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster, "workspace": "team-a"}); n != 0 {
		t.Fatalf("disruption series of the workspace left: %d", n)
	}
	if n := ExternalDisruptionTotal.DeletePartialMatch(prometheus.Labels{"cluster": cluster}); n != 1 {
		t.Fatalf("disruption series of the other workspace = %d, want 1", n)
	}
}

// A scrape while the host of a cluster's client changes always finds an info
// series for the cluster, and the old host's series goes.
func TestSetClusterClientNeverLeavesClusterWithoutInfo(t *testing.T) {
	const cluster = "cluster-host-change"
	DeleteClusterSeries(cluster)
	SetClusterClient(cluster, "https://apiserver-0.example:6443", true)
	countInfo := func() int {
		n := 0
		ch := make(chan prometheus.Metric, 64)
		go func() { ClusterClientInfo.Collect(ch); close(ch) }()
		for m := range ch {
			var pb dto.Metric
			if err := m.Write(&pb); err != nil {
				t.Error(err)
			}
			for _, l := range pb.GetLabel() {
				if l.GetName() == "cluster" && l.GetValue() == cluster {
					n++
				}
			}
		}
		return n
	}
	done := make(chan struct{})
	empty := make(chan int, 1)
	go func() {
		defer close(empty)
		seen := 0
		for {
			select {
			case <-done:
				empty <- seen
				return
			default:
			}
			if countInfo() == 0 {
				seen++
			}
		}
	}()
	for i := 0; i < 5000; i++ {
		SetClusterClient(cluster, fmt.Sprintf("https://apiserver-%d.example:6443", i%2), true)
	}
	close(done)
	if seen := <-empty; seen != 0 {
		t.Fatalf("%d scrapes found no info series for the cluster", seen)
	}
	if n := countInfo(); n != 1 {
		t.Fatalf("info series = %d, want 1", n)
	}
	DeleteClusterSeries(cluster)
	if n := countInfo(); n != 0 {
		t.Fatalf("info series after removal = %d, want 0", n)
	}
}

// Removing a cluster removes every per-cluster series, including the dispatch
// and low utilization counters.
func TestDeleteClusterSeriesRemovesEveryClusterSeries(t *testing.T) {
	const cluster = "cluster-gone-all"
	DispatchTotal.WithLabelValues(cluster, "success").Inc()
	LowUtilDetectedTotal.WithLabelValues(cluster, "ws1").Inc()
	LowUtilStoppedTotal.WithLabelValues(cluster, "ws1").Inc()
	LowUtilSkippedNoDataTotal.WithLabelValues(cluster, "ws1").Inc()
	LowUtilEvaluatedTotal.WithLabelValues(cluster, "ws1", "cluster.kind").Inc()
	LowUtilClusterSkippedTotal.WithLabelValues(cluster, "error").Inc()
	DeleteClusterSeries(cluster)
	labels := prometheus.Labels{"cluster": cluster}
	for name, v := range map[string]*prometheus.CounterVec{
		"dispatch": DispatchTotal, "detected": LowUtilDetectedTotal, "stopped": LowUtilStoppedTotal,
		"no_data": LowUtilSkippedNoDataTotal, "evaluated": LowUtilEvaluatedTotal, "skipped": LowUtilClusterSkippedTotal,
	} {
		if n := v.DeletePartialMatch(labels); n != 0 {
			t.Errorf("%s: %d series left", name, n)
		}
	}
}

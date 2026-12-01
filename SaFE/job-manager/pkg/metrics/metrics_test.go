/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"strings"
	"testing"
	"time"

	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestMetricsRegisteredAndUsable(t *testing.T) {
	// Exercise every metric so the WithLabelValues paths and registration are covered.
	ScheduleCycleDuration.Observe(0.1)
	SchedulerUnschedulableTotal.WithLabelValues(ReasonInsufficient).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonDependency).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonCronjob).Inc()
	SchedulerUnschedulableTotal.WithLabelValues(ReasonSource).Inc()
	SchedulerScheduledTotal.WithLabelValues("dev").Inc()
	SchedulerQueueDepth.WithLabelValues("dev").Set(3)
	SchedulerPreemptionsTotal.WithLabelValues("dev").Inc()
	DispatchTotal.WithLabelValues("c1", "success").Inc()
	DispatchTotal.WithLabelValues("c1", "error").Inc()
	DispatchDuration.Observe(0.2)
	WorkloadPhaseTotal.WithLabelValues("Running").Inc()
	WorkloadRescheduleTotal.Inc()
	LowUtilDetectedTotal.WithLabelValues("c1").Inc()
	LowUtilStoppedTotal.WithLabelValues("c1").Inc()
	LowUtilSkippedNoDataTotal.WithLabelValues("c1").Inc()
	LowUtilClusterSkippedTotal.WithLabelValues("c1", "unsupported").Inc()
	SetClusterClient("c1", "https://apiserver.c1.example:6443", true)
	IncClusterWatchError("c1", "pods")
	SetClusterInformerLastEvent("c1", "pods", time.Now())
	IncExternalDisruption("c1", "dev", "Evicted", "")
	ObserveExternalPodDelete("c1", -time.Second)
	IncExternalPodForceDelete("c1")
	SetExternalClusterReport("c1", NewExternalClusterReport(map[string]struct{}{"dev": {}}), time.Now())

	names := map[string]bool{
		"safe_scheduler_schedule_cycle_duration_seconds":         false,
		"safe_scheduler_unschedulable_total":                     false,
		"safe_scheduler_scheduled_total":                         false,
		"safe_scheduler_queue_depth":                             false,
		"safe_scheduler_preemptions_total":                       false,
		"safe_dispatcher_dispatch_total":                         false,
		"safe_dispatch_duration_seconds":                         false,
		"safe_workload_phase_total":                              false,
		"safe_workload_reschedule_total":                         false,
		"safe_low_util_detected_total":                           false,
		"safe_low_util_stopped_total":                            false,
		"safe_low_util_skipped_no_data_total":                    false,
		"safe_low_util_cluster_skipped_total":                    false,
		"safe_cluster_client_info":                               false,
		"safe_cluster_client_valid":                              false,
		"safe_cluster_watch_errors_total":                        false,
		"safe_cluster_informer_last_event_timestamp_seconds":     false,
		"safe_external_disruption_total":                         false,
		"safe_external_pod_delete_seconds":                       false,
		"safe_external_pod_force_delete_total":                   false,
		"safe_external_reconcile_last_success_timestamp_seconds": false,
		"safe_external_dataplane_pods":                           false,
		"safe_external_pod_state_mismatch":                       false,
		"safe_external_orphans":                                  false,
		"safe_external_budget_gpu":                               false,
		"safe_external_idle_nodes":                               false,
		"safe_external_node_idle_oldest_seconds":                 false,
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
}

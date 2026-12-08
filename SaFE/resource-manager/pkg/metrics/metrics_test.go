/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestMetricsRegisteredAndUsable(t *testing.T) {
	ClusterProvisionTotal.WithLabelValues("created").Inc()
	ClusterProvisionTotal.WithLabelValues("failed").Inc()
	ClusterProvisionDuration.WithLabelValues("created").Observe(120)
	ClusterDeprovisionTotal.WithLabelValues("deleted").Inc()
	ClusterReconcileErrorsTotal.WithLabelValues("default_addon").Inc()
	NodeManageTotal.WithLabelValues("managed").Inc()
	NodeManageTotal.WithLabelValues("failed").Inc()
	NodeUnmanageTotal.WithLabelValues("unmanaged").Inc()
	NodeMachineProbeTotal.WithLabelValues("ready").Inc()
	NodeMachineProbeTotal.WithLabelValues("ssh_failed").Inc()
	NodeBootstrapCommandTotal.WithLabelValues("authorize", "succeeded").Inc()
	NodeBootstrapCommandTotal.WithLabelValues("harbor_ca", "failed").Inc()
	ExporterSyncTotal.WithLabelValues("workload", "success").Inc()
	ExporterSyncDuration.WithLabelValues("workload").Observe(0.05)
	ExporterQueueDepth.WithLabelValues("fault").Set(2)
	ExporterTTLDroppedTotal.WithLabelValues("model").Inc()
	FaultCreatedTotal.WithLabelValues("gpu_xgmi").Inc()
	FaultTaintTotal.WithLabelValues("add", "success").Inc()
	FaultRetryExhaustedTotal.Inc()
	OpsJobPhaseTotal.WithLabelValues("reboot", "Failed", "timeout").Inc()
	OpsJobDuration.WithLabelValues("reboot").Observe(30)
	OpsJobTimeoutTotal.WithLabelValues("reboot").Inc()
	WorkspacePhaseTotal.WithLabelValues("Running").Inc()
	WorkspaceNodeBindingTotal.WithLabelValues("bind", "success").Inc()
	GithubSyncBacklog.Set(5)
	GithubSyncTotal.WithLabelValues("success").Inc()

	names := map[string]bool{
		"safe_cluster_provision_total":            false,
		"safe_cluster_provision_duration_seconds": false,
		"safe_cluster_deprovision_total":          false,
		"safe_cluster_reconcile_errors_total":     false,
		"safe_node_manage_total":                  false,
		"safe_node_unmanage_total":                false,
		"safe_node_machine_probe_total":           false,
		"safe_node_bootstrap_command_total":       false,
		"safe_exporter_sync_total":                false,
		"safe_exporter_sync_duration_seconds":     false,
		"safe_exporter_queue_depth":               false,
		"safe_exporter_ttl_dropped_total":         false,
		"safe_fault_created_total":                false,
		"safe_fault_taint_total":                  false,
		"safe_fault_retry_exhausted_total":        false,
		"safe_opsjob_phase_total":                 false,
		"safe_opsjob_duration_seconds":            false,
		"safe_opsjob_timeout_total":               false,
		"safe_workspace_phase_total":              false,
		"safe_workspace_node_binding_total":       false,
		"safe_github_sync_backlog":                false,
		"safe_github_sync_total":                  false,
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

func TestExternalMetricsRegistered(t *testing.T) {
	const cluster = "cluster-registered"
	SetExternalNodes(cluster, "team-a", nil)
	SetExternalNodeCRMismatch(cluster, MismatchVKWithoutCR, 0)
	SetExternalNodeLeaseRemaining(cluster, "team-a", time.Hour, true)
	SetExternalBudget(cluster, "team-a", 8, time.Now())
	SetClusterClientCertExpiry(cluster, time.Now())
	defer DeleteClusterSeries(cluster)

	names := map[string]bool{
		"safe_external_nodes":                               false,
		"safe_external_node_cr_mismatch":                    false,
		"safe_external_node_lease_remaining_min_seconds":    false,
		"safe_external_budget_gpu":                          false,
		"safe_external_budget_sync_timestamp_seconds":       false,
		"safe_cluster_client_cert_expiry_timestamp_seconds": false,
		"safe_cluster_client_cert_invalid":                  false,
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

func TestDeleteClusterSeries(t *testing.T) {
	SetExternalNodes("cluster-a", "team-a", map[string]int{ExternalNodeReady: 2})
	SetExternalNodeCRMismatch("cluster-a", MismatchCRWithoutVK, 1)
	SetExternalNodeLeaseRemaining("cluster-a", "team-a", time.Minute, true)
	SetExternalBudget("cluster-a", "team-a", 8, time.Now())
	SetClusterClientCertInvalid("cluster-a")
	SetExternalBudget("cluster-b", "team-b", 4, time.Now())
	defer DeleteClusterSeries("cluster-b")

	DeleteClusterSeries("cluster-a")

	for _, c := range []*prometheus.GaugeVec{ExternalNodes, ExternalNodeCRMismatch, ExternalNodeLeaseRemainingMin,
		ExternalBudgetGPU, ExternalBudgetSyncTimestamp, ClusterClientCertExpiry, ClusterClientCertInvalid} {
		if n := c.DeletePartialMatch(prometheus.Labels{"cluster": "cluster-a"}); n != 0 {
			t.Errorf("%d series of cluster-a left", n)
		}
	}
	if !ExternalBudgetGPU.DeleteLabelValues("cluster-b", "team-b", BudgetHard) {
		t.Error("series of cluster-b must stay")
	}
}

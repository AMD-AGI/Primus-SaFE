/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package metrics defines resource-manager business metrics (cluster
// provisioning, node management). They are registered on the controller-runtime
// registry so they are exposed on the existing /metrics endpoint (pull).
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// ClusterProvisionTotal counts data-plane cluster create outcomes.
	ClusterProvisionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_cluster_provision_total",
		Help: "Total cluster provision (create) outcomes, by result (created/failed).",
	}, []string{"result"})

	// ClusterProvisionDuration measures cluster create wall time (kubespray run).
	ClusterProvisionDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_cluster_provision_duration_seconds",
		Help:    "Cluster provision (create) duration in seconds, by result.",
		Buckets: []float64{60, 180, 300, 600, 1200, 1800, 3600, 7200},
	}, []string{"result"})

	// ClusterDeprovisionTotal counts data-plane cluster delete/reset outcomes.
	ClusterDeprovisionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_cluster_deprovision_total",
		Help: "Total cluster deprovision (delete/reset) outcomes, by result (deleted/failed).",
	}, []string{"result"})

	// ClusterReconcileErrorsTotal counts which reconcile guarantee step failed.
	ClusterReconcileErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_cluster_reconcile_errors_total",
		Help: "Total cluster reconcile errors, by failing step.",
	}, []string{"step"})

	// NodeManageTotal counts node scale-up (manage) outcomes.
	NodeManageTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_node_manage_total",
		Help: "Total node manage (scale-up) outcomes, by result (managed/failed).",
	}, []string{"result"})

	// NodeUnmanageTotal counts node scale-down (unmanage) outcomes.
	NodeUnmanageTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_node_unmanage_total",
		Help: "Total node unmanage (scale-down) outcomes, by result (unmanaged/failed).",
	}, []string{"result"})

	// NodeMachineProbeTotal counts machine-level (SSH/hostname) probe outcomes.
	NodeMachineProbeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_node_machine_probe_total",
		Help: "Total node machine probe outcomes, by result (ready/ssh_failed/hostname_failed).",
	}, []string{"result"})

	// NodeBootstrapCommandTotal counts bootstrap command outcomes (authorize, harbor cert).
	NodeBootstrapCommandTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_node_bootstrap_command_total",
		Help: "Total node bootstrap command outcomes, by command and result.",
	}, []string{"command", "result"})

	// --- exporter (CRD -> PostgreSQL) ---

	// ExporterSyncTotal counts DB sync outcomes per resource kind.
	ExporterSyncTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_exporter_sync_total",
		Help: "Total resource DB-export sync outcomes, by kind and result.",
	}, []string{"kind", "result"})

	// ExporterSyncDuration measures DB sync latency per resource kind.
	ExporterSyncDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_exporter_sync_duration_seconds",
		Help:    "Resource DB-export sync duration in seconds, by kind.",
		Buckets: prometheus.DefBuckets,
	}, []string{"kind"})

	// ExporterQueueDepth reports the exporter work queue depth per kind.
	ExporterQueueDepth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_exporter_queue_depth",
		Help: "Exporter work-queue depth, by kind.",
	}, []string{"kind"})

	// ExporterTTLDroppedTotal counts records dropped after the export TTL expires.
	ExporterTTLDroppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_exporter_ttl_dropped_total",
		Help: "Total records permanently dropped by the exporter after TTL, by kind.",
	}, []string{"kind"})

	// --- fault ---

	// FaultCreatedTotal counts fault CR creations by monitor id (fault type).
	FaultCreatedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_fault_created_total",
		Help: "Total faults created, by monitor id.",
	}, []string{"monitor_id"})

	// FaultTaintTotal counts node taint add/remove outcomes for faults.
	FaultTaintTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_fault_taint_total",
		Help: "Total fault node taint operations, by action and result.",
	}, []string{"action", "result"})

	// FaultRetryExhaustedTotal counts faults that exhausted their retry budget.
	FaultRetryExhaustedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_fault_retry_exhausted_total",
		Help: "Total faults that exceeded the maximum retry count.",
	})

	// --- opsjob ---

	// OpsJobPhaseTotal counts opsjob terminal phases by type and reason.
	OpsJobPhaseTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_opsjob_phase_total",
		Help: "Total opsjob completions, by type, phase and reason.",
	}, []string{"type", "phase", "reason"})

	// OpsJobDuration measures opsjob run duration by type.
	OpsJobDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_opsjob_duration_seconds",
		Help:    "OpsJob run duration in seconds, by type.",
		Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1800, 3600},
	}, []string{"type"})

	// OpsJobTimeoutTotal counts opsjob timeouts by type.
	OpsJobTimeoutTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_opsjob_timeout_total",
		Help: "Total opsjob timeouts, by type.",
	}, []string{"type"})

	// --- workspace ---

	// WorkspacePhaseTotal counts workspace phase transitions.
	WorkspacePhaseTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_workspace_phase_total",
		Help: "Total workspace phase transitions, by phase.",
	}, []string{"phase"})

	// WorkspaceNodeBindingTotal counts node bind/unbind outcomes for workspaces.
	WorkspaceNodeBindingTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_workspace_node_binding_total",
		Help: "Total workspace node bind/unbind operations, by action and result.",
	}, []string{"action", "result"})

	// WorkspaceExpectationExpiredTotal counts node expectations abandoned because the label
	// round trip never completed.
	//
	// This is the alert signal for the failure the deadline bounds. A non-zero rate means node
	// bindings are being written whose label never makes it back to the admin plane, and each
	// one cost the workspace a stalled reconcile until a prune cleared it. Counted per node,
	// because that is the granularity a deadline is kept and dropped at.
	//
	// Unlabelled on purpose: the workspace and node names are in the warning log this is
	// incremented next to, and workspaces come and go, so a label here would be unbounded
	// cardinality for something already recorded elsewhere.
	WorkspaceExpectationExpiredTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_workspace_expectation_expired_total",
		Help: "Total workspace node expectations abandoned after the label round trip timed out.",
	})

	// WorkspacePolicyWriteBackFailuresTotal counts failed write-backs of PolicyConfig
	// results into the legacy workspace fields. Each failure is retried by the next reconcile;
	// until then the legacy fields lag behind. Unlabelled for the same reason as above; the
	// workspace is in the error log.
	WorkspacePolicyWriteBackFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_workspace_policy_writeback_failures_total",
		Help: "Total failed write-backs of PolicyConfig results into the legacy workspace fields.",
	})

	// --- github workflow sync ---

	// GithubSyncBacklog reports the number of unsynced GitHub workflow runs picked
	// up in the last batch (capped at the batch size).
	GithubSyncBacklog = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "safe_github_sync_backlog",
		Help: "Unsynced GitHub workflow runs fetched in the last sync batch.",
	})

	// GithubSyncTotal counts per-run GitHub sync outcomes.
	GithubSyncTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_github_sync_total",
		Help: "Total GitHub workflow-run sync outcomes, by result.",
	}, []string{"result"})

	// --- addon ---

	AddonHealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_addon_healthy",
		Help: "Health of each running Addon as probed: 1 healthy, 0 unhealthy, -1 unknown.",
	}, []string{"addon", "cluster"})

	// --- post training ---

	PostTrainingRuns = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_post_training_runs",
		Help: "Unfinished Post Training runs, by status and stage.",
	}, []string{"status", "stage"})
	PostTrainingRunsStalled = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "safe_post_training_runs_stalled",
		Help: "Post Training runs marked stalled, lost launchers included.",
	})
	PostTrainingReconcileErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_post_training_reconcile_errors_total",
		Help: "Total Post Training reconcile errors, by reason.",
	}, []string{"reason"})
	PostTrainingMetricParseFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_post_training_metric_parse_failures_total",
		Help: "Total metric lines the launchers failed to parse, as reported in their heartbeats.",
	})
	PostTrainingMetricRejectedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_post_training_metric_rejected_total",
		Help: "Total metric points skipped for an invalid name, value or step.",
	})
	PostTrainingLogLinesSkippedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_post_training_log_lines_skipped_total",
		Help: "Total submitter log lines skipped for being too long.",
	})
	PostTrainingMetricGapsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_post_training_metric_gaps_total",
		Help: "Total Post Training runs that got a metric gap.",
	})
	PostTrainingRegistryLoadFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_post_training_registry_load_failures_total",
		Help: "Total rejected Post Training registry versions.",
	})

	// --- external workspaces ---

	// ExternalNodes counts the virtual kubelet nodes of an external workspace, by state. The
	// states do not overlap: a cordoned node is cordoned whatever its Ready condition says.
	ExternalNodes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_nodes",
		Help: "Virtual kubelet nodes of an external workspace, by state (ready/not_ready/cordoned).",
	}, []string{"cluster", "workspace", "state"})

	// ExternalNodeCRMismatch counts the virtual kubelet nodes of the external workspaces of a
	// cluster that have no SaFE Node, and the SaFE Nodes whose virtual kubelet is gone, once
	// they have been so for longer than the settle time.
	ExternalNodeCRMismatch = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_node_cr_mismatch",
		Help: "Virtual kubelet nodes and SaFE Nodes of a cluster that have no counterpart, by kind (vk_without_cr/cr_without_vk).",
	}, []string{"cluster", "kind"})

	// ExternalNodeLeaseRemainingMin is the smallest remaining lease among the virtual kubelet
	// nodes of an external workspace that carry a lease end. A workspace none of whose nodes
	// carries one has no series.
	ExternalNodeLeaseRemainingMin = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_node_lease_remaining_min_seconds",
		Help: "Smallest remaining lease in seconds among the virtual kubelet nodes of an external workspace; negative once expired.",
	}, []string{"cluster", "workspace"})

	// ExternalBudgetGPU is the GPU limit of the budget quota of an external workspace, as
	// state="hard". job-manager exports the running and waiting states of the same metric
	// from its own process; the two never set the same state.
	ExternalBudgetGPU = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_budget_gpu",
		Help: "GPUs of an external workspace by state: hard is the limit of its budget quota, running and waiting are requested by its unfinished pods.",
	}, []string{"cluster", "workspace", "state"})

	// ExternalBudgetSyncTimestamp is when the budget quota of an external workspace was last
	// read. A quota that does not exist is a successful read of a zero budget.
	ExternalBudgetSyncTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_budget_sync_timestamp_seconds",
		Help: "Unix time of the last successful read of the budget quota of an external workspace.",
	}, []string{"cluster", "workspace"})

	// --- cluster client ---

	// ClusterClientCertExpiry is the NotAfter of the client certificate SaFE holds for a
	// data-plane cluster. A certificate that does not parse has no series here and is 1 in
	// ClusterClientCertInvalid.
	ClusterClientCertExpiry = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_cluster_client_cert_expiry_timestamp_seconds",
		Help: "Unix time at which the client certificate SaFE uses for a data-plane cluster expires.",
	}, []string{"cluster"})

	// ClusterClientCertInvalid is 1 when the client certificate of a ready data-plane cluster
	// is missing or does not parse, and 0 when it parses.
	ClusterClientCertInvalid = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_cluster_client_cert_invalid",
		Help: "1 when the client certificate SaFE holds for a ready data-plane cluster is missing or does not parse, 0 when it parses.",
	}, []string{"cluster"})
)

// Values of the state label of safe_external_nodes.
const (
	ExternalNodeReady    = "ready"
	ExternalNodeNotReady = "not_ready"
	ExternalNodeCordoned = "cordoned"
)

// Values of the kind label of safe_external_node_cr_mismatch.
const (
	MismatchVKWithoutCR = "vk_without_cr"
	MismatchCRWithoutVK = "cr_without_vk"
)

var externalNodeStates = []string{ExternalNodeReady, ExternalNodeNotReady, ExternalNodeCordoned}

// SetExternalNodes publishes the node counts of an external workspace. Every state is set, to
// zero when no node is in it, so a count that drops to zero is reported as zero.
func SetExternalNodes(cluster, workspace string, counts map[string]int) {
	for _, state := range externalNodeStates {
		ExternalNodes.WithLabelValues(cluster, workspace, state).Set(float64(counts[state]))
	}
}

// SetExternalNodeLeaseRemaining publishes the smallest remaining lease of an external
// workspace, or removes its series when ok is false: no node of it carries a lease end.
func SetExternalNodeLeaseRemaining(cluster, workspace string, remaining time.Duration, ok bool) {
	if !ok {
		ExternalNodeLeaseRemainingMin.DeleteLabelValues(cluster, workspace)
		return
	}
	ExternalNodeLeaseRemainingMin.WithLabelValues(cluster, workspace).Set(remaining.Seconds())
}

// SetExternalNodeCRMismatch publishes the count of one mismatch kind of a cluster.
func SetExternalNodeCRMismatch(cluster, kind string, n int) {
	ExternalNodeCRMismatch.WithLabelValues(cluster, kind).Set(float64(n))
}

// DeleteExternalNodeWorkspaceSeries removes the node series of a workspace that is no longer
// external on the cluster.
func DeleteExternalNodeWorkspaceSeries(cluster, workspace string) {
	labels := prometheus.Labels{"cluster": cluster, "workspace": workspace}
	ExternalNodes.DeletePartialMatch(labels)
	ExternalNodeLeaseRemainingMin.DeletePartialMatch(labels)
}

// DeleteExternalNodeClusterSeries removes every node series of a cluster.
func DeleteExternalNodeClusterSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	ExternalNodes.DeletePartialMatch(labels)
	ExternalNodeCRMismatch.DeletePartialMatch(labels)
	ExternalNodeLeaseRemainingMin.DeletePartialMatch(labels)
}

// BudgetHard is the value of the state label of safe_external_budget_gpu set here.
const BudgetHard = "hard"

// SetExternalBudget publishes the GPU limit of the budget quota of an external workspace and
// the time it was read.
func SetExternalBudget(cluster, workspace string, hardGPU int64, at time.Time) {
	ExternalBudgetGPU.WithLabelValues(cluster, workspace, BudgetHard).Set(float64(hardGPU))
	ExternalBudgetSyncTimestamp.WithLabelValues(cluster, workspace).Set(float64(at.Unix()))
}

// DeleteExternalBudgetSeries removes the budget series of a workspace that is gone or no
// longer external, on any cluster.
func DeleteExternalBudgetSeries(workspace string) {
	labels := prometheus.Labels{"workspace": workspace}
	ExternalBudgetGPU.DeletePartialMatch(labels)
	ExternalBudgetSyncTimestamp.DeletePartialMatch(labels)
}

// DeleteClusterSeries removes every series of a data-plane cluster that is removed.
func DeleteClusterSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	DeleteExternalNodeClusterSeries(cluster)
	ExternalBudgetGPU.DeletePartialMatch(labels)
	ExternalBudgetSyncTimestamp.DeletePartialMatch(labels)
	DeleteClusterClientCertSeries(cluster)
}

// SetClusterClientCertExpiry publishes the expiry of a client certificate that parsed.
func SetClusterClientCertExpiry(cluster string, notAfter time.Time) {
	ClusterClientCertExpiry.WithLabelValues(cluster).Set(float64(notAfter.Unix()))
	ClusterClientCertInvalid.WithLabelValues(cluster).Set(0)
}

// SetClusterClientCertInvalid publishes a client certificate that is missing or does not
// parse. Its expiry series is removed rather than set to a time it does not have.
func SetClusterClientCertInvalid(cluster string) {
	ClusterClientCertExpiry.DeleteLabelValues(cluster)
	ClusterClientCertInvalid.WithLabelValues(cluster).Set(1)
}

// DeleteClusterClientCertSeries removes the certificate series of a cluster.
func DeleteClusterClientCertSeries(cluster string) {
	ClusterClientCertExpiry.DeleteLabelValues(cluster)
	ClusterClientCertInvalid.DeleteLabelValues(cluster)
}

func init() {
	ctrlmetrics.Registry.MustRegister(
		ClusterProvisionTotal,
		ClusterProvisionDuration,
		ClusterDeprovisionTotal,
		ClusterReconcileErrorsTotal,
		NodeManageTotal,
		NodeUnmanageTotal,
		NodeMachineProbeTotal,
		NodeBootstrapCommandTotal,
		ExporterSyncTotal,
		ExporterSyncDuration,
		ExporterQueueDepth,
		ExporterTTLDroppedTotal,
		FaultCreatedTotal,
		FaultTaintTotal,
		FaultRetryExhaustedTotal,
		OpsJobPhaseTotal,
		OpsJobDuration,
		OpsJobTimeoutTotal,
		WorkspacePhaseTotal,
		WorkspaceNodeBindingTotal,
		WorkspaceExpectationExpiredTotal,
		WorkspacePolicyWriteBackFailuresTotal,
		GithubSyncBacklog,
		GithubSyncTotal,
		AddonHealthy,
		PostTrainingRuns,
		PostTrainingRunsStalled,
		PostTrainingReconcileErrorsTotal,
		PostTrainingMetricParseFailuresTotal,
		PostTrainingMetricRejectedTotal,
		PostTrainingLogLinesSkippedTotal,
		PostTrainingMetricGapsTotal,
		PostTrainingRegistryLoadFailuresTotal,
		ExternalNodes,
		ExternalNodeCRMismatch,
		ExternalNodeLeaseRemainingMin,
		ExternalBudgetGPU,
		ExternalBudgetSyncTimestamp,
		ClusterClientCertExpiry,
		ClusterClientCertInvalid,
	)
}

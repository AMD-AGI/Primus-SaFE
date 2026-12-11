/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package metrics defines job-manager business metrics (scheduler, dispatcher,
// syncer). They are registered on the controller-runtime registry so they are
// exposed on the existing /metrics endpoint and collected via pull.
package metrics

import (
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// Unschedulable reason keys (bounded cardinality).
const (
	ReasonInsufficient = "insufficient"
	ReasonDependency   = "dependency"
	ReasonCronjob      = "cronjob"
	ReasonSource       = "source"
	// ReasonUserQuota: the ceiling of the user or of one of the user's teams holds the
	// workload, or could not be checked.
	ReasonUserQuota = "user_quota"
)

// Queue reasons: why a workload waits in the scheduling queue, set by the scheduler where
// it decides the wait, next to the message it shows. They are the values of the reason
// label of safe_scheduler_queued_workloads and the stageReason of an external workload
// whose stage is queued, so they are CamelCase tokens as the other waiting reasons in
// stageReason. The set is fixed: a wait the scheduler gives no reason for is
// QueueReasonOther.
const (
	// QueueReasonUserQuota: the ceiling of the user, or the total of one of the user's
	// teams, cannot take the request.
	QueueReasonUserQuota = "UserQuota"
	// QueueReasonUserQuotaCheckFailed: the ceilings of the user could not be checked.
	QueueReasonUserQuotaCheckFailed = "UserQuotaCheckFailed"
	// QueueReasonInsufficientResources: the workspace has not enough resources left.
	QueueReasonInsufficientResources = "InsufficientResources"
	// QueueReasonExternalBudgetMissing: the request names a resource the budget of an
	// external workspace does not list.
	QueueReasonExternalBudgetMissing = "ExternalBudgetMissing"
	// QueueReasonQueuedBehind: no reason of its own, the workload waits behind earlier or
	// higher priority workloads.
	QueueReasonQueuedBehind = "QueuedBehind"
	// QueueReasonDependency: a workload it depends on has not completed.
	QueueReasonDependency = "Dependency"
	// QueueReasonScheduledStart: the start time of its cron schedule has not come.
	QueueReasonScheduledStart = "ScheduledStart"
	// QueueReasonSourceWorkload: the source workload of the workspace is still running.
	QueueReasonSourceWorkload = "SourceWorkload"
	// QueueReasonExternalCapacity: the workload waits for external capacity.
	QueueReasonExternalCapacity = "ExternalCapacity"
	// QueueReasonOther: any other wait.
	QueueReasonOther = "Other"
)

// QueueReasons lists every queue reason.
var QueueReasons = []string{
	QueueReasonUserQuota, QueueReasonUserQuotaCheckFailed, QueueReasonInsufficientResources,
	QueueReasonExternalBudgetMissing, QueueReasonQueuedBehind, QueueReasonDependency,
	QueueReasonScheduledStart, QueueReasonSourceWorkload, QueueReasonExternalCapacity,
	QueueReasonOther,
}

// QueueReasonLabel returns reason when it is a queue reason, and QueueReasonOther for any
// other value, an empty one included.
func QueueReasonLabel(reason string) string {
	if contains(QueueReasons, reason) {
		return reason
	}
	return QueueReasonOther
}

var (
	// ScheduleCycleDuration measures one full scheduleWorkloads cycle.
	ScheduleCycleDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "safe_scheduler_schedule_cycle_duration_seconds",
		Help:    "Duration of a scheduler scheduling cycle in seconds.",
		Buckets: prometheus.DefBuckets,
	})

	// SchedulerUnschedulableTotal counts unschedulable decisions by reason.
	SchedulerUnschedulableTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_scheduler_unschedulable_total",
		Help: "Total workloads that could not be scheduled, by reason.",
	}, []string{"reason"})

	// SchedulerScheduledTotal counts workloads marked as scheduled.
	SchedulerScheduledTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_scheduler_scheduled_total",
		Help: "Total workloads marked as scheduled, by workspace.",
	}, []string{"workspace"})

	// SchedulerQueueDepth reports the number of queued (unscheduled) workloads.
	SchedulerQueueDepth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_scheduler_queue_depth",
		Help: "Number of workloads waiting in the scheduling queue, by workspace.",
	}, []string{"workspace"})

	// SchedulerQueuedWorkloads reports the queued workloads of a workspace by queue
	// reason; summed over reason it equals SchedulerQueueDepth.
	SchedulerQueuedWorkloads = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_scheduler_queued_workloads",
		Help: "Number of workloads waiting in the scheduling queue, by workspace and queue reason.",
	}, []string{"workspace", "reason"})

	// SchedulerPreemptionsTotal counts preemptions performed to free resources.
	SchedulerPreemptionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_scheduler_preemptions_total",
		Help: "Total workloads preempted to free resources, by workspace.",
	}, []string{"workspace"})

	// DispatchTotal counts dispatch reconcile outcomes.
	DispatchTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_dispatcher_dispatch_total",
		Help: "Total workload dispatch reconcile results, by data-plane cluster and result (success/error/unrecoverable).",
	}, []string{"cluster", "result"})

	// DispatchDuration measures dispatching a workload to the data plane.
	DispatchDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "safe_dispatch_duration_seconds",
		Help:    "Duration of dispatching a workload to the data plane in seconds.",
		Buckets: prometheus.DefBuckets,
	})

	// WorkloadPhaseTotal counts workload phase assignments observed by the syncer.
	WorkloadPhaseTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_workload_phase_total",
		Help: "Total workload phase assignments observed by the syncer, by phase.",
	}, []string{"phase"})

	// WorkloadRescheduleTotal counts syncer-triggered reschedules.
	WorkloadRescheduleTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "safe_workload_reschedule_total",
		Help: "Total workload reschedules triggered by the syncer.",
	})

	// CICDFailureEnrichmentDuration measures the OpenSearch lookup that enriches a
	// failed CI/CD workload with the ARC controller error. A timeout drops the
	// enrichment silently, so the failure result is the only signal it happened.
	CICDFailureEnrichmentDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_cicd_failure_enrichment_duration_seconds",
		Help:    "Duration of the ARC controller log lookup for CI/CD failure enrichment, by result.",
		Buckets: prometheus.DefBuckets,
	}, []string{"result"})

	// LowUtilDetectedTotal counts workloads first found idle under a low GPU utilization policy.
	LowUtilDetectedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_detected_total",
		Help: "Total workloads first found idle under a low GPU utilization policy, by cluster and workspace.",
	}, []string{"cluster", "workspace"})

	// LowUtilStoppedTotal counts workloads stopped by a low GPU utilization policy.
	LowUtilStoppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_stopped_total",
		Help: "Total workloads stopped by a low GPU utilization policy, by cluster and workspace.",
	}, []string{"cluster", "workspace"})

	// LowUtilSkippedNoDataTotal counts evaluations left undecided because Robust
	// returned too few samples, so the workload's state was not changed.
	LowUtilSkippedNoDataTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_skipped_no_data_total",
		Help: "Total low GPU utilization evaluations skipped for missing samples, by cluster and workspace.",
	}, []string{"cluster", "workspace"})

	// LowUtilEvaluatedTotal counts the evaluations of workloads under a low GPU utilization
	// policy, decided or skipped for missing samples. With LowUtilSkippedNoDataTotal it gives
	// the share of workloads the policy cannot judge.
	LowUtilEvaluatedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_evaluated_total",
		Help: "Total low GPU utilization evaluations, by cluster, workspace and policy source.",
	}, []string{"cluster", "workspace", "source"})

	// LowUtilClusterSkippedTotal counts evaluation rounds that skipped a whole cluster.
	LowUtilClusterSkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_cluster_skipped_total",
		Help: "Total low GPU utilization rounds that skipped a cluster, by reason (unsupported/no_client/stale/window_pending/error).",
	}, []string{"cluster", "reason"})

	// ClusterClientInfo maps a data-plane cluster to the apiserver host its client
	// talks to, so the client-go rest_client_* series (labelled by host) can be
	// joined to a cluster.
	ClusterClientInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_cluster_client_info",
		Help: "Always 1: the apiserver host the client of a data-plane cluster talks to.",
	}, []string{"cluster", "host"})

	// ClusterClientValid reports whether the client of a data-plane cluster is
	// usable: a watch error that cannot be retried marks it invalid until it is rebuilt.
	ClusterClientValid = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_cluster_client_valid",
		Help: "1 when the client of a data-plane cluster is valid, 0 when it waits to be rebuilt.",
	}, []string{"cluster"})

	// ClusterWatchErrorsTotal counts the watch errors the informers of a cluster report.
	ClusterWatchErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_cluster_watch_errors_total",
		Help: "Total watch errors reported by the informers of a data-plane cluster, by resource.",
	}, []string{"cluster", "resource"})

	// ClusterInformerLastEventTimestamp is when an informer last delivered an add,
	// update or delete. A periodic resync replays the cache and is not counted.
	ClusterInformerLastEventTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_cluster_informer_last_event_timestamp_seconds",
		Help: "Unix time of the last event an informer of a data-plane cluster delivered, by resource.",
	}, []string{"cluster", "resource"})

	// ExternalDisruptionTotal counts the pods on the external path that went with
	// a DisruptionTarget condition whose status is True, each pod once. cause is
	// the condition's reason; reason is the pod's status.reason, a label only.
	ExternalDisruptionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_external_disruption_total",
		Help: "Total external pods that went with a DisruptionTarget condition set to True, by pod status reason and condition reason.",
	}, []string{"cluster", "workspace", "reason", "cause"})

	// ExternalPodDeleteSeconds measures how long an external pod took to go once
	// its deletion was requested.
	ExternalPodDeleteSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_external_pod_delete_seconds",
		Help:    "Seconds from the deletion request of an external pod until it was gone.",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600, 1800},
	}, []string{"cluster"})

	// ExternalPodForceDeleteTotal counts the external pods the syncer force-deleted.
	ExternalPodForceDeleteTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_external_pod_force_delete_total",
		Help: "Total external pods force-deleted because they were still there after the grace delay.",
	}, []string{"cluster"})

	// ExternalReconcileLastSuccess is when the reconciliation of an external
	// cluster last completed. A pass that fails leaves it, and every other
	// reconciliation series, as the last successful pass set them.
	ExternalReconcileLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_reconcile_last_success_timestamp_seconds",
		Help: "Unix time of the last successful reconciliation of an external cluster.",
	}, []string{"cluster"})

	// ExternalReconcileFailuresTotal counts the reconciliation passes of an
	// external cluster that published nothing, by the stage that failed
	// (dataplane lists or workload records) and why (timeout or error).
	ExternalReconcileFailuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_external_reconcile_failures_total",
		Help: "Reconciliation passes of an external cluster that published nothing, by stage and reason.",
	}, []string{"cluster", "stage", "reason"})

	// ExternalReconcileListUnavailable is 1 for a list of the last successful
	// pass that the client of the cluster may not read: the pass took it as
	// empty, so the series drawn from it read zero.
	ExternalReconcileListUnavailable = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_reconcile_list_unavailable",
		Help: "1 when the last successful reconciliation of an external cluster could not read a list (forbidden) and took it as empty.",
	}, []string{"cluster", "resource"})

	// ExternalDataplanePods counts the workload pods an external cluster holds,
	// as listed from its apiserver.
	ExternalDataplanePods = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_dataplane_pods",
		Help: "Workload pods listed from an external cluster, by workspace and phase.",
	}, []string{"cluster", "workspace", "phase"})

	// ExternalPodStateMismatch counts the pods on which an external cluster and
	// the pod records of SaFE disagree for longer than the settle time of the kind.
	ExternalPodStateMismatch = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_pod_state_mismatch",
		Help: "Pods on which an external cluster and the SaFE pod records disagree, by workspace and kind.",
	}, []string{"cluster", "workspace", "kind"})

	// ExternalOrphans counts the objects in an external cluster whose workload
	// has ended or no longer exists.
	ExternalOrphans = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_orphans",
		Help: "Objects in an external cluster whose workload has ended or no longer exists, by kind.",
	}, []string{"cluster", "kind"})

	// ExternalBudgetGPU sums the GPUs requested by the pods of an external
	// workspace that are not done: running ones are bound to a node, waiting
	// ones hold budget while they wait for one.
	ExternalBudgetGPU = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_budget_gpu",
		Help: "GPUs of an external workspace by state: hard is the limit of its budget quota, running and waiting are requested by its unfinished pods.",
	}, []string{"cluster", "workspace", "state"})

	// ExternalIdleNodes counts the virtual nodes of an external workspace that
	// carry no unfinished workload pod.
	ExternalIdleNodes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_idle_nodes",
		Help: "Virtual nodes of an external workspace that carry no unfinished workload pod.",
	}, []string{"cluster", "workspace"})

	// ExternalNodeIdleOldestSeconds is how long the longest idle virtual node of
	// an external workspace has carried no workload pod, as far as the objects show.
	ExternalNodeIdleOldestSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_node_idle_oldest_seconds",
		Help: "Seconds the longest idle virtual node of an external workspace has carried no workload pod.",
	}, []string{"cluster", "workspace"})

	// ExternalStageSeconds measures how long the workloads of an external workspace
	// stayed in a stage, observed once when a workload leaves it.
	ExternalStageSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "safe_external_stage_seconds",
		Help:    "Seconds an external workload spent in a stage, observed when it left the stage.",
		Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 28800, 86400},
	}, []string{"cluster", "workspace", "stage"})

	// ExternalProvisioningTotal counts the outcomes of the ProvisioningRequests of
	// external gangs, each outcome of a request once.
	ExternalProvisioningTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_external_provisioning_total",
		Help: "Total outcomes of the ProvisioningRequests of external gangs, by result.",
	}, []string{"cluster", "workspace", "result"})
	// ExternalWorkloadsLeaseShortfall counts the dispatched workloads of an
	// external workspace with a pod on a virtual node whose lease ends before
	// the workload's timeout does. The leases come from the node list, so the
	// gauge reads zero while that list is unavailable.
	ExternalWorkloadsLeaseShortfall = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_workloads_lease_shortfall",
		Help: "Workloads of an external workspace whose remaining runtime exceeds the lease of a node they run on. " +
			"Zero is not reliable while safe_external_reconcile_list_unavailable{resource=\"nodes\"} is 1.",
	}, []string{"cluster", "workspace"})

	// ExternalWorkloadsTimeoutWhileWaiting counts the workloads of an external
	// workspace that wait, in the SaFE queue or dispatched with no unfinished
	// pod on a node, while their timeout runs.
	ExternalWorkloadsTimeoutWhileWaiting = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "safe_external_workloads_timeout_while_waiting",
		Help: "Workloads of an external workspace that wait while their timeout runs: queued, " +
			"or dispatched with no unfinished pod on a node (a pod waits for a node, or there is no pod yet).",
	}, []string{"cluster", "workspace"})
)

// Values of the result label of safe_external_provisioning_total.
const (
	ProvisioningProvisioned     = "provisioned"
	ProvisioningFailed          = "failed"
	ProvisioningBookingExpired  = "booking_expired"
	ProvisioningCapacityRevoked = "capacity_revoked"
)

// Value of the stage label of safe_external_workloads for a workload whose stage is
// empty or not one of the stages, as on an object written before stages were recorded.
const StageUnknown = "unknown"

var provisioningResults = []string{
	ProvisioningProvisioned, ProvisioningFailed, ProvisioningBookingExpired, ProvisioningCapacityRevoked,
}

// externalStages are the values of the stage label, in the order of a dispatch generation.
var externalStages = []string{
	v1.ExternalStageQueued, v1.ExternalStageProvisioning, v1.ExternalStageWaitingNode,
	v1.ExternalStageStarting, v1.ExternalStageRunning, v1.ExternalStageReleasing,
}

// ObserveExternalStage records that a workload of an external workspace spent d in
// stage. A stage outside the enumeration is not recorded.
func ObserveExternalStage(cluster, workspace, stage string, d time.Duration) {
	if !contains(externalStages, stage) {
		return
	}
	if d < 0 {
		d = 0
	}
	ExternalStageSeconds.WithLabelValues(cluster, workspace, stage).Observe(d.Seconds())
}

// IncExternalProvisioning counts one outcome of a ProvisioningRequest. A result outside
// the enumeration is not counted.
func IncExternalProvisioning(cluster, workspace, result string) {
	if !contains(provisioningResults, result) {
		return
	}
	ExternalProvisioningTotal.WithLabelValues(cluster, workspace, result).Inc()
}

// Values of the kind label of safe_external_pod_state_mismatch.
const (
	MismatchMissingInSafe = "missing_in_safe"
	MismatchMissingInVK   = "missing_in_vk"
	MismatchPhaseDiff     = "phase_diff"
)

// Values of the kind label of safe_external_orphans.
const (
	OrphanPod                 = "pod"
	OrphanProvisioningRequest = "provisioning_request"
	OrphanPodTemplate         = "pod_template"
)

// Values of the state label of safe_external_budget_gpu.
const (
	BudgetRunning = "running"
	BudgetWaiting = "waiting"
)

// Values of the resource label of safe_external_reconcile_list_unavailable:
// the lists a pass can do without.
const (
	ListNodes                = "nodes"
	ListPodTemplates         = "podtemplates"
	ListProvisioningRequests = "provisioningrequests"
)

// Values of the stage and reason labels of safe_external_reconcile_failures_total.
const (
	StageDataplane = "dataplane"
	StageRecords   = "records"
	ReasonTimeout  = "timeout"
	ReasonError    = "error"
)

var (
	mismatchKinds  = []string{MismatchMissingInSafe, MismatchMissingInVK, MismatchPhaseDiff}
	orphanKinds    = []string{OrphanPod, OrphanProvisioningRequest, OrphanPodTemplate}
	budgetStates   = []string{BudgetRunning, BudgetWaiting}
	podPhases      = []string{"Pending", "Running", "Succeeded", "Failed", "Unknown"}
	optionalLists  = []string{ListNodes, ListPodTemplates, ListProvisioningRequests}
	failureStages  = []string{StageDataplane, StageRecords}
	failureReasons = []string{ReasonTimeout, ReasonError}
)

// PodPhaseLabel bounds a pod phase to the five phases Kubernetes defines; an
// empty or any other value becomes Unknown.
func PodPhaseLabel(phase string) string {
	for _, p := range podPhases {
		if p == phase {
			return p
		}
	}
	return "Unknown"
}

// ExternalWorkspaceReport is what one reconciliation pass found for one
// external workspace. Pods is keyed by PodPhaseLabel, Mismatch by mismatch
// kind and BudgetGPU by budget state.
type ExternalWorkspaceReport struct {
	Pods       map[string]int
	Mismatch   map[string]int
	BudgetGPU  map[string]int64
	IdleNodes  int
	IdleOldest time.Duration
	// LeaseShortfall and TimeoutWhileWaiting count workloads, see
	// ExternalWorkloadsLeaseShortfall and ExternalWorkloadsTimeoutWhileWaiting.
	LeaseShortfall      int
	TimeoutWhileWaiting int
}

// ExternalClusterReport is what one reconciliation pass found for one external
// cluster: a report per external workspace, the orphans by kind, and the
// optional lists it could not read.
type ExternalClusterReport struct {
	Workspaces  map[string]*ExternalWorkspaceReport
	Orphans     map[string]int
	Unavailable map[string]bool
}

// NewExternalClusterReport returns an empty report for the given workspaces.
func NewExternalClusterReport(workspaces map[string]struct{}) *ExternalClusterReport {
	report := &ExternalClusterReport{
		Workspaces:  make(map[string]*ExternalWorkspaceReport, len(workspaces)),
		Orphans:     map[string]int{},
		Unavailable: map[string]bool{},
	}
	for ws := range workspaces {
		report.Workspaces[ws] = &ExternalWorkspaceReport{
			Pods:      map[string]int{},
			Mismatch:  map[string]int{},
			BudgetGPU: map[string]int64{},
		}
	}
	return report
}

// SetExternalClusterReport publishes a successful pass. Every combination of
// a workspace of the report with each phase, kind and state is set, to zero
// when nothing was found, so a value that drops to zero is reported as zero.
func SetExternalClusterReport(cluster string, report *ExternalClusterReport, at time.Time) {
	for ws, r := range report.Workspaces {
		for _, phase := range podPhases {
			ExternalDataplanePods.WithLabelValues(cluster, ws, phase).Set(float64(r.Pods[phase]))
		}
		for _, kind := range mismatchKinds {
			ExternalPodStateMismatch.WithLabelValues(cluster, ws, kind).Set(float64(r.Mismatch[kind]))
		}
		for _, state := range budgetStates {
			ExternalBudgetGPU.WithLabelValues(cluster, ws, state).Set(float64(r.BudgetGPU[state]))
		}
		ExternalIdleNodes.WithLabelValues(cluster, ws).Set(float64(r.IdleNodes))
		ExternalNodeIdleOldestSeconds.WithLabelValues(cluster, ws).Set(r.IdleOldest.Seconds())
		ExternalWorkloadsLeaseShortfall.WithLabelValues(cluster, ws).Set(float64(r.LeaseShortfall))
		ExternalWorkloadsTimeoutWhileWaiting.WithLabelValues(cluster, ws).Set(float64(r.TimeoutWhileWaiting))
	}
	for _, kind := range orphanKinds {
		ExternalOrphans.WithLabelValues(cluster, kind).Set(float64(report.Orphans[kind]))
	}
	for _, resource := range optionalLists {
		v := 0.0
		if report.Unavailable[resource] {
			v = 1
		}
		ExternalReconcileListUnavailable.WithLabelValues(cluster, resource).Set(v)
	}
	ExternalReconcileLastSuccess.WithLabelValues(cluster).Set(float64(at.Unix()))
}

// IncExternalReconcileFailure counts a pass of a cluster that published
// nothing. Stage and reason outside their enumerations count as error.
func IncExternalReconcileFailure(cluster, stage, reason string) {
	if !contains(failureStages, stage) {
		stage = StageDataplane
	}
	if !contains(failureReasons, reason) {
		reason = ReasonError
	}
	ExternalReconcileFailuresTotal.WithLabelValues(cluster, stage, reason).Inc()
}

func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

// SetSchedulerQueue records the workloads waiting in the scheduling queue of a workspace,
// counted by queue reason. Every queue reason is set, to zero when no workload has it, so
// a reason that cleared does not keep its last value. A key outside QueueReasons counts
// as QueueReasonOther.
func SetSchedulerQueue(workspace string, queued map[string]int) {
	byReason := make(map[string]int, len(QueueReasons))
	depth := 0
	for reason, n := range queued {
		byReason[QueueReasonLabel(reason)] += n
		depth += n
	}
	for _, reason := range QueueReasons {
		SchedulerQueuedWorkloads.WithLabelValues(workspace, reason).Set(float64(byReason[reason]))
	}
	SchedulerQueueDepth.WithLabelValues(workspace).Set(float64(depth))
}

// DeleteSchedulerWorkspaceSeries removes the scheduling queue series of a workspace that
// no longer exists.
func DeleteSchedulerWorkspaceSeries(workspace string) {
	SchedulerQueueDepth.DeleteLabelValues(workspace)
	SchedulerQueuedWorkloads.DeletePartialMatch(prometheus.Labels{"workspace": workspace})
}

// DeleteExternalWorkspaceSeries removes the series of a workspace that is no
// longer external on the cluster: those of the reconciliation, and its
// disruption counts.
func DeleteExternalWorkspaceSeries(cluster, workspace string) {
	labels := prometheus.Labels{"cluster": cluster, "workspace": workspace}
	ExternalDataplanePods.DeletePartialMatch(labels)
	ExternalPodStateMismatch.DeletePartialMatch(labels)
	ExternalBudgetGPU.DeletePartialMatch(labels)
	ExternalIdleNodes.DeletePartialMatch(labels)
	ExternalNodeIdleOldestSeconds.DeletePartialMatch(labels)
	ExternalWorkloadsLeaseShortfall.DeletePartialMatch(labels)
	ExternalWorkloadsTimeoutWhileWaiting.DeletePartialMatch(labels)
	ExternalDisruptionTotal.DeletePartialMatch(labels)
	ExternalStageSeconds.DeletePartialMatch(labels)
	ExternalProvisioningTotal.DeletePartialMatch(labels)
}

// DeleteExternalReconcileSeries removes every reconciliation series of a cluster.
func DeleteExternalReconcileSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	ExternalReconcileLastSuccess.DeletePartialMatch(labels)
	ExternalReconcileFailuresTotal.DeletePartialMatch(labels)
	ExternalReconcileListUnavailable.DeletePartialMatch(labels)
	ExternalDataplanePods.DeletePartialMatch(labels)
	ExternalPodStateMismatch.DeletePartialMatch(labels)
	ExternalOrphans.DeletePartialMatch(labels)
	ExternalBudgetGPU.DeletePartialMatch(labels)
	ExternalIdleNodes.DeletePartialMatch(labels)
	ExternalNodeIdleOldestSeconds.DeletePartialMatch(labels)
	ExternalWorkloadsLeaseShortfall.DeletePartialMatch(labels)
	ExternalWorkloadsTimeoutWhileWaiting.DeletePartialMatch(labels)
}

// Values a bounded label takes when the value read from an object is empty or
// not admitted.
const (
	LabelValueNone  = "none"
	LabelValueOther = "other"
)

// boundedLabel admits the values of a label that is read from an object, so
// that its cardinality stays bounded whatever the object holds: a value must be
// a short token, and at most limit distinct values are admitted per process,
// the first ones seen. An empty value becomes LabelValueNone and any other
// value LabelValueOther.
type boundedLabel struct {
	mu      sync.Mutex
	pattern *regexp.Regexp
	limit   int
	seen    map[string]struct{}
}

func newBoundedLabel(pattern string, limit int) *boundedLabel {
	return &boundedLabel{
		pattern: regexp.MustCompile(pattern),
		limit:   limit,
		seen:    map[string]struct{}{},
	}
}

// value returns the label value to record for v.
func (b *boundedLabel) value(v string) string {
	if v == "" {
		return LabelValueNone
	}
	if len(v) > 63 || !b.pattern.MatchString(v) {
		return LabelValueOther
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.seen[v]; ok {
		return v
	}
	if len(b.seen) >= b.limit {
		return LabelValueOther
	}
	b.seen[v] = struct{}{}
	return v
}

// admitted reports whether v has been admitted as a value of its own, without
// admitting it.
func (b *boundedLabel) admitted(v string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.seen[v]
	return ok
}

// resourceLabel bounds the resource of an informer: a lowercase plural resource
// name taken from a ResourceTemplate.
var resourceLabel = newBoundedLabel(`^[a-z][a-z0-9.-]*$`, 32)

// disruptionReasonLabel and disruptionCauseLabel bound a pod's status.reason
// and the reason of its DisruptionTarget condition: CamelCase tokens.
var (
	disruptionReasonLabel = newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 16)
	disruptionCauseLabel  = newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 16)
)

// IncExternalDisruption counts one external pod that went with a
// DisruptionTarget condition of reason cause; reason is its status.reason.
func IncExternalDisruption(cluster, workspace, reason, cause string) {
	ExternalDisruptionTotal.WithLabelValues(cluster, workspace,
		disruptionReasonLabel.value(reason), disruptionCauseLabel.value(cause)).Inc()
}

// ObserveExternalPodDelete records how long an external pod took to go.
func ObserveExternalPodDelete(cluster string, d time.Duration) {
	if d < 0 {
		d = 0
	}
	ExternalPodDeleteSeconds.WithLabelValues(cluster).Observe(d.Seconds())
}

// IncExternalPodForceDelete counts one external pod force-deleted.
func IncExternalPodForceDelete(cluster string) {
	ExternalPodForceDeleteTotal.WithLabelValues(cluster).Inc()
}

// clusterClientHosts is the host each cluster's info series was set with.
var clusterClientHosts = struct {
	sync.Mutex
	hosts map[string]string
}{hosts: map[string]string{}}

// SetClusterClient records the apiserver host and the validity of the client
// of a cluster, replacing the host recorded before. The new host's series is
// set before the old one is deleted, so a scrape always finds one.
func SetClusterClient(cluster, endpoint string, valid bool) {
	host := endpoint
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		host = u.Host
	}
	clusterClientHosts.Lock()
	ClusterClientInfo.WithLabelValues(cluster, host).Set(1)
	if old, ok := clusterClientHosts.hosts[cluster]; ok && old != host {
		ClusterClientInfo.DeleteLabelValues(cluster, old)
	}
	clusterClientHosts.hosts[cluster] = host
	clusterClientHosts.Unlock()
	SetClusterClientValid(cluster, valid)
}

func deleteClusterClientInfo(cluster string) {
	clusterClientHosts.Lock()
	defer clusterClientHosts.Unlock()
	ClusterClientInfo.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	delete(clusterClientHosts.hosts, cluster)
}

// SetClusterClientValid records whether the client of a cluster is valid.
func SetClusterClientValid(cluster string, valid bool) {
	v := 0.0
	if valid {
		v = 1
	}
	ClusterClientValid.WithLabelValues(cluster).Set(v)
}

// IncClusterWatchError counts one watch error of an informer of a cluster.
func IncClusterWatchError(cluster, resource string) {
	ClusterWatchErrorsTotal.WithLabelValues(cluster, resourceLabel.value(resource)).Inc()
}

// SetClusterInformerLastEvent records when an informer of a cluster delivered an event.
func SetClusterInformerLastEvent(cluster, resource string, at time.Time) {
	ClusterInformerLastEventTimestamp.WithLabelValues(cluster, resourceLabel.value(resource)).
		Set(float64(at.Unix()))
}

// DeleteClusterResourceSeries removes the series of one informer of a cluster.
// A resource never admitted as a label value of its own has no series of its
// own: it admits nothing, and the shared series it was folded into stay.
func DeleteClusterResourceSeries(cluster, resource string) {
	if !resourceLabel.admitted(resource) {
		return
	}
	labels := prometheus.Labels{"cluster": cluster, "resource": resource}
	ClusterWatchErrorsTotal.Delete(labels)
	ClusterInformerLastEventTimestamp.Delete(labels)
}

// DeleteClusterSeries removes every series of a data-plane cluster.
func DeleteClusterSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	DispatchTotal.DeletePartialMatch(labels)
	LowUtilDetectedTotal.DeletePartialMatch(labels)
	LowUtilStoppedTotal.DeletePartialMatch(labels)
	LowUtilSkippedNoDataTotal.DeletePartialMatch(labels)
	LowUtilEvaluatedTotal.DeletePartialMatch(labels)
	LowUtilClusterSkippedTotal.DeletePartialMatch(labels)
	deleteClusterClientInfo(cluster)
	ClusterClientValid.DeletePartialMatch(labels)
	ClusterWatchErrorsTotal.DeletePartialMatch(labels)
	ClusterInformerLastEventTimestamp.DeletePartialMatch(labels)
	ExternalDisruptionTotal.DeletePartialMatch(labels)
	ExternalPodDeleteSeconds.DeletePartialMatch(labels)
	ExternalPodForceDeleteTotal.DeletePartialMatch(labels)
	ExternalStageSeconds.DeletePartialMatch(labels)
	ExternalProvisioningTotal.DeletePartialMatch(labels)
	StopEventRunsTotal.DeletePartialMatch(labels)
	StopEventsTotal.DeletePartialMatch(labels)
	DeleteExternalReconcileSeries(cluster)
}

// ObserveCICDFailureEnrichment records one enrichment lookup. It matches the
// cicdlog.SearchOptions.Observe signature so it can be passed straight through.
func ObserveCICDFailureEnrichment(start time.Time, err *error) {
	result := "success"
	if err != nil && *err != nil {
		result = "error"
	}
	CICDFailureEnrichmentDuration.WithLabelValues(result).Observe(time.Since(start).Seconds())
}

// Outcomes of one recording of the stop events of a workload (StopEventRunsTotal).
const (
	// StopEventRunRecorded: the pods were listed and each got its event, or had it already, or failed.
	StopEventRunRecorded = "recorded"
	// StopEventRunNoPods: the workload had no pod on the data plane to record on.
	StopEventRunNoPods = "no_pods"
	// StopEventRunNoClient: there was no client for the workload's data-plane cluster.
	StopEventRunNoClient = "no_client"
	// StopEventRunListFailed: the pods of the workload could not be listed.
	StopEventRunListFailed = "list_failed"
)

// Results of recording the stop event of one pod (StopEventsTotal).
const (
	StopEventCreated = "created"
	StopEventExists  = "exists"
	StopEventFailed  = "failed"
	// StopEventSkipped: a pod that had terminated, for a workload deleted without a stop reason.
	StopEventSkipped = "skipped"
)

var (
	// StopEventRunsTotal counts the recordings of the stop events of a workload that job-manager removes, by
	// data-plane cluster and outcome. A cluster whose workloads are removed while this shows no "recorded", or
	// shows "no_client" or "list_failed", is not getting its stop events.
	StopEventRunsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_stop_event_runs_total",
		Help: "Recordings of the stop events of a removed workload, by data-plane cluster and outcome " +
			"(recorded/no_pods/no_client/list_failed).",
	}, []string{"cluster", "outcome"})

	// StopEventsTotal counts the stop events of single pods, by data-plane cluster, event reason and result.
	StopEventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_stop_events_total",
		Help: "Stop events of data-plane pods, by data-plane cluster, event reason and result " +
			"(created/exists/failed/skipped).",
	}, []string{"cluster", "reason", "result"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		StopEventRunsTotal,
		StopEventsTotal,
		ScheduleCycleDuration,
		SchedulerUnschedulableTotal,
		SchedulerScheduledTotal,
		SchedulerQueueDepth,
		SchedulerQueuedWorkloads,
		SchedulerPreemptionsTotal,
		DispatchTotal,
		DispatchDuration,
		WorkloadPhaseTotal,
		WorkloadRescheduleTotal,
		CICDFailureEnrichmentDuration,
		LowUtilDetectedTotal,
		LowUtilStoppedTotal,
		LowUtilSkippedNoDataTotal,
		LowUtilEvaluatedTotal,
		LowUtilClusterSkippedTotal,
		ClusterClientInfo,
		ClusterClientValid,
		ClusterWatchErrorsTotal,
		ClusterInformerLastEventTimestamp,
		ExternalDisruptionTotal,
		ExternalPodDeleteSeconds,
		ExternalPodForceDeleteTotal,
		ExternalReconcileLastSuccess,
		ExternalReconcileFailuresTotal,
		ExternalReconcileListUnavailable,
		ExternalDataplanePods,
		ExternalPodStateMismatch,
		ExternalOrphans,
		ExternalBudgetGPU,
		ExternalIdleNodes,
		ExternalNodeIdleOldestSeconds,
		ExternalStageSeconds,
		ExternalProvisioningTotal,
		ExternalWorkloadsLeaseShortfall,
		ExternalWorkloadsTimeoutWhileWaiting,
	)
}

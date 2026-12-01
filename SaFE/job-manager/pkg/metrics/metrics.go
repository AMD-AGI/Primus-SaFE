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
)

// Unschedulable reason keys (bounded cardinality).
const (
	ReasonInsufficient = "insufficient"
	ReasonDependency   = "dependency"
	ReasonCronjob      = "cronjob"
	ReasonSource       = "source"
)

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
		Help: "Total workloads first found idle under a low GPU utilization policy, by cluster.",
	}, []string{"cluster"})

	// LowUtilStoppedTotal counts workloads stopped by a low GPU utilization policy.
	LowUtilStoppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_stopped_total",
		Help: "Total workloads stopped by a low GPU utilization policy, by cluster.",
	}, []string{"cluster"})

	// LowUtilSkippedNoDataTotal counts evaluations left undecided because Robust
	// returned too few samples, so the workload's state was not changed.
	LowUtilSkippedNoDataTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_skipped_no_data_total",
		Help: "Total low GPU utilization evaluations skipped for missing samples, by cluster.",
	}, []string{"cluster"})

	// LowUtilClusterSkippedTotal counts evaluation rounds that skipped a whole cluster.
	LowUtilClusterSkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_low_util_cluster_skipped_total",
		Help: "Total low GPU utilization rounds that skipped a cluster, by reason (unsupported/no_client/error).",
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
	// a pod status.reason or a DisruptionTarget condition, each pod once.
	ExternalDisruptionTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_external_disruption_total",
		Help: "Total external pods that went with a status reason or a DisruptionTarget condition, by reason and cause.",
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
)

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

// resourceLabel bounds the resource of an informer: a lowercase plural resource
// name taken from a ResourceTemplate.
var resourceLabel = newBoundedLabel(`^[a-z][a-z0-9.-]*$`, 32)

// disruptionReasonLabel and disruptionCauseLabel bound a pod's status.reason
// and the reason of its DisruptionTarget condition: CamelCase tokens.
var (
	disruptionReasonLabel = newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 16)
	disruptionCauseLabel  = newBoundedLabel(`^[A-Za-z][A-Za-z0-9]*$`, 16)
)

// IncExternalDisruption counts one external pod that went with reason or cause.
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

// SetClusterClient records the apiserver host and the validity of the client
// of a cluster, replacing the host recorded before.
func SetClusterClient(cluster, endpoint string, valid bool) {
	host := endpoint
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		host = u.Host
	}
	ClusterClientInfo.DeletePartialMatch(prometheus.Labels{"cluster": cluster})
	ClusterClientInfo.WithLabelValues(cluster, host).Set(1)
	SetClusterClientValid(cluster, valid)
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
func DeleteClusterResourceSeries(cluster, resource string) {
	labels := prometheus.Labels{"cluster": cluster, "resource": resourceLabel.value(resource)}
	ClusterWatchErrorsTotal.Delete(labels)
	ClusterInformerLastEventTimestamp.Delete(labels)
}

// DeleteClusterSeries removes every series of a data-plane cluster.
func DeleteClusterSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	ClusterClientInfo.DeletePartialMatch(labels)
	ClusterClientValid.DeletePartialMatch(labels)
	ClusterWatchErrorsTotal.DeletePartialMatch(labels)
	ClusterInformerLastEventTimestamp.DeletePartialMatch(labels)
	ExternalDisruptionTotal.DeletePartialMatch(labels)
	ExternalPodDeleteSeconds.DeletePartialMatch(labels)
	ExternalPodForceDeleteTotal.DeletePartialMatch(labels)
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

func init() {
	ctrlmetrics.Registry.MustRegister(
		ScheduleCycleDuration,
		SchedulerUnschedulableTotal,
		SchedulerScheduledTotal,
		SchedulerQueueDepth,
		SchedulerPreemptionsTotal,
		DispatchTotal,
		DispatchDuration,
		WorkloadPhaseTotal,
		WorkloadRescheduleTotal,
		CICDFailureEnrichmentDuration,
		LowUtilDetectedTotal,
		LowUtilStoppedTotal,
		LowUtilSkippedNoDataTotal,
		LowUtilClusterSkippedTotal,
		ClusterClientInfo,
		ClusterClientValid,
		ClusterWatchErrorsTotal,
		ClusterInformerLastEventTimestamp,
		ExternalDisruptionTotal,
		ExternalPodDeleteSeconds,
		ExternalPodForceDeleteTotal,
	)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dataplaneclient

import (
	"encoding/json"
	"time"
)

// Workload is one workload record. ID and SafeUID are empty for a workload SaFE did not dispatch;
// UID is the uid of the object in the cluster. Phase and FinishedAt are the stored ones; where the
// record stores none they are derived from its instances: Running when one is running, Failed
// when all have ended and one failed, Succeeded when all succeeded, Pending otherwise; finished
// when all have ended, at the latest end. Stop is the earliest stop event a user or SaFE stopped
// one of its instances with, nil without one; the apiserver is to fill a nil one from the
// Workload's own record, so until it does nil means unknown, not that nothing stopped it.
type Workload struct {
	ID         string     `json:"id"`
	SafeUID    string     `json:"safe_uid"`
	UID        string     `json:"uid"`
	Name       string     `json:"name"`
	Namespace  string     `json:"namespace"`
	Workspace  string     `json:"workspace"`
	Kind       string     `json:"kind"`
	User       string     `json:"user"`
	InfraType  string     `json:"infra_type"`
	Phase      string     `json:"phase"`
	GPURequest int        `json:"gpu_request"`
	ParentUID  string     `json:"parent_uid"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DeletedAt  *time.Time `json:"deleted_at,omitempty"`
	Stop       *Stop      `json:"stop"`
}

// Kinds of Stop. A kind not listed is a stop reason SaFE or Kubernetes added since, as written.
const (
	StopManual         = "manual"
	StopTimeout        = "timeout"
	StopLowUtilization = "low_utilization"
	StopOwnerEnded     = "owner_ended"
	StopDeleted        = "deleted"
	StopEnded          = "ended"
	StopUnspecified    = "unspecified"
	StopPreempted      = "preempted"
	StopEvicted        = "evicted"
	StopTaintEviction  = "taint_eviction"
	StopNodeLost       = "node_lost"
	StopNodeShutdown   = "node_shutdown"
)

// Stop says what stopped an instance or a workload. Kind is one of the Stop* kinds; Actor is
// user:<name>, platform, scheduler, kubelet, eviction-api, taint-manager or pod-gc, empty when not
// known; Time is nil when not known; Message is the stop's own message (the AdminStopped or the
// DisruptionTarget condition's). An instance's stop is its newest stop event from job-manager, else
// its DisruptionTarget condition, else deleted when its deletion was requested before it ended.
type Stop struct {
	Kind    string     `json:"kind"`
	Actor   string     `json:"actor"`
	Time    *time.Time `json:"time"`
	Message string     `json:"message"`
}

// WorkloadResponse is the answer of GET /workloads/{uid}.
type WorkloadResponse struct {
	Workload
	ServerTime time.Time `json:"server_time"`
}

// WorkloadList is a page of GET /workloads; Continue is empty on the last page.
type WorkloadList struct {
	Items      []Workload `json:"items"`
	Total      int        `json:"total"`
	Continue   string     `json:"continue"`
	ServerTime time.Time  `json:"server_time"`
}

// ListWorkloadsOptions filter GET /workloads; zero values do not filter. Start and End select the
// workloads whose run overlaps them.
type ListWorkloadsOptions struct {
	ID        string
	Name      string
	Namespace string
	Workspace string
	Kind      string
	Phase     string
	Start     time.Time
	End       time.Time
	Limit     int
	Continue  string
}

// Instance is one pod of a workload. Containers is empty until the pod's containers are recorded.
// Stop is nil when nothing stopped the pod.
type Instance struct {
	PodUID    string `json:"pod_uid"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Node      string `json:"node"`
	IP        string `json:"ip"`
	Phase     string `json:"phase"`
	Image     string `json:"image"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	// Reason and Message are the pod's own (status.reason, status.message), apart from each
	// container's.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Role and ReplicaIndex are the pod's replica type and index in its job.
	Role         string     `json:"role,omitempty"`
	ReplicaIndex *int       `json:"replica_index,omitempty"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
	Scheduled    *Scheduled `json:"scheduled,omitempty"`
	ImagePull    *ImagePull `json:"image_pull,omitempty"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	// PendingSeconds runs from CreatedAt to the first start of a container of the pod.
	PendingSeconds *float64   `json:"pending_seconds,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	// DeletedAt is when the pod's deletion was requested.
	DeletedAt  *time.Time  `json:"deleted_at,omitempty"`
	UpdatedAt  *time.Time  `json:"updated_at,omitempty"`
	Waiting    []Waiting   `json:"waiting,omitempty"`
	Stop       *Stop       `json:"stop"`
	Containers []Container `json:"containers,omitempty"`
}

// Scheduled is a pod's PodScheduled condition: reason Scheduled once a node took it, else why not.
type Scheduled struct {
	Reason  string     `json:"reason"`
	Message string     `json:"message,omitempty"`
	Time    *time.Time `json:"time,omitempty"`
}

// Waiting is one reason a pod waited for, with when it was first seen.
type Waiting struct {
	Reason  string     `json:"reason"`
	Message string     `json:"message,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
}

// ImagePull is when a pod's image pulls ran before it started: the first Pulling event and the last
// Pulled one up to the first start of the container that started last; while a container has not
// started, every one so far. FinishedAt is nil while a pull is still running.
type ImagePull struct {
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Container is one container of a pod. State is waiting, running or terminated, empty before the
// kubelet reports one; ExitCode, Signal, Reason, Message, StartedAt and FinishedAt are that state's.
// LastTermination is how the previous run of a container that restarted ended.
type Container struct {
	Name            string       `json:"name"`
	Image           string       `json:"image"`
	State           string       `json:"state"`
	RestartCount    int          `json:"restart_count"`
	ExitCode        *int         `json:"exit_code,omitempty"`
	Signal          *int         `json:"signal,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Message         string       `json:"message,omitempty"`
	StartedAt       *time.Time   `json:"started_at,omitempty"`
	FinishedAt      *time.Time   `json:"finished_at,omitempty"`
	LastTermination *Termination `json:"last_termination,omitempty"`
}

// Termination is how a container run ended (Kubernetes' lastState.terminated). Signal is set only
// when the kubelet reports one.
type Termination struct {
	ExitCode   int        `json:"exit_code"`
	Signal     *int       `json:"signal,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// InstanceList is the answer of GET /workloads/{uid}/instances: every pod, oldest first, at most
// 5000; Truncated says there were more.
type InstanceList struct {
	WorkloadUID string     `json:"workload_uid"`
	Items       []Instance `json:"items"`
	Truncated   bool       `json:"truncated,omitempty"`
	ServerTime  time.Time  `json:"server_time"`
}

// TrainingMetrics is what training-analyzer recorded for a workload, per data source.
type TrainingMetrics struct {
	WorkloadUID string           `json:"workload_uid"`
	Sources     []TrainingSource `json:"sources"`
	Truncated   bool             `json:"truncated,omitempty"`
	ServerTime  time.Time        `json:"server_time"`
}

// TrainingSource is one data source of a workload's training points and the metric names that
// have a number in at least one of them.
type TrainingSource struct {
	Source          string    `json:"source"`
	Points          int64     `json:"points"`
	FirstIteration  int       `json:"first_iteration"`
	LastIteration   int       `json:"last_iteration"`
	FirstRecordedAt time.Time `json:"first_recorded_at"`
	LastRecordedAt  time.Time `json:"last_recorded_at"`
	Metrics         []string  `json:"metrics"`
}

// TrainingPoints is one page of a workload's training points; Continue is empty on the last.
type TrainingPoints struct {
	WorkloadUID string          `json:"workload_uid"`
	Items       []TrainingPoint `json:"items"`
	Continue    string          `json:"continue"`
	ServerTime  time.Time       `json:"server_time"`
}

// TrainingPoint is the numeric metrics one data source recorded for one iteration of one run.
type TrainingPoint struct {
	Source     string             `json:"source"`
	Serial     int                `json:"serial"`
	Iteration  int                `json:"iteration"`
	Node       string             `json:"node,omitempty"`
	RecordedAt time.Time          `json:"recorded_at"`
	Metrics    map[string]float64 `json:"metrics"`
}

// MaxTrainingPoints is the largest page of training points dataplane-api returns.
const MaxTrainingPoints = 5000

// TrainingPointsOptions select a page of training points: of one source when Source is set (any
// case), with those of Metrics only when it is set (a point carrying none of them is left out), by
// iteration, the newest first with Order OrderDesc.
type TrainingPointsOptions struct {
	Source   string
	Metrics  []string
	Limit    int
	Order    string
	Continue string
}

// OrderDesc pages training points from the newest iteration back.
const OrderDesc = "desc"

// EventObject is the object an event is about.
type EventObject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// EventSource is the component that reported an event.
type EventSource struct {
	Component string `json:"component"`
	Host      string `json:"host"`
}

// Event is one Kubernetes event.
type Event struct {
	EventUID       string      `json:"event_uid"`
	Namespace      string      `json:"namespace"`
	PodName        string      `json:"pod_name"`
	PodUID         string      `json:"pod_uid"`
	ContainerName  string      `json:"container_name"`
	Involved       EventObject `json:"involved"`
	Type           string      `json:"type"`
	Reason         string      `json:"reason"`
	Message        string      `json:"message"`
	FirstTimestamp time.Time   `json:"first_timestamp"`
	LastTimestamp  time.Time   `json:"last_timestamp"`
	Count          int         `json:"count"`
	Source         EventSource `json:"source"`
}

// EventList is a page of GET /events, newest first; Continue is empty on the last page. Truncated
// says the workload asked for has more than 200 objects or 5000 pods, of which the newest are
// covered.
type EventList struct {
	Items      []Event   `json:"items"`
	Continue   string    `json:"continue"`
	Truncated  bool      `json:"truncated,omitempty"`
	ServerTime time.Time `json:"server_time"`
}

// ListEventsOptions filter GET /events; zero values do not filter. Start and End select the events
// seen during them. Workload is the SaFE id, the SaFE uid or the uid of the object in the cluster:
// the events of the workload's own objects and of its pods.
type ListEventsOptions struct {
	Workload     string
	Namespace    string
	PodUID       string
	PodName      string
	InvolvedKind string
	InvolvedName string
	Reason       string
	Start        time.Time
	End          time.Time
	Limit        int
	Continue     string
}

// Alert states.
const (
	AlertFiring   = "firing"
	AlertResolved = "resolved"
)

// Alert is one firing of an alert, from FiredAt to ResolvedAt; the firings of one alert share its
// Fingerprint. NodeName and WorkloadID are what it is about; WorkloadID is the uid of the top
// workload, SaFE's for a SaFE Workload.
type Alert struct {
	ID          int64             `json:"id"`
	Fingerprint string            `json:"fingerprint"`
	AlertName   string            `json:"alert_name"`
	Severity    string            `json:"severity"`
	Status      string            `json:"status"`
	Source      string            `json:"source"`
	NodeName    string            `json:"node_name"`
	WorkloadID  string            `json:"workload_id"`
	Message     string            `json:"message"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	FiredAt     time.Time         `json:"fired_at"`
	ResolvedAt  *time.Time        `json:"resolved_at"`
	// LastSeen is when a source last reported the alert firing.
	LastSeen time.Time `json:"last_seen"`
	// Firings is, with Latest, how many times the alert fired in the range; this is its newest firing.
	Firings int `json:"firings,omitempty"`
}

// AlertResponse is the body of GET /alerts/{id}.
type AlertResponse struct {
	Alert
	ServerTime time.Time `json:"server_time"`
}

// AlertList is a page of GET /alerts, newest FiredAt first; Continue is empty on the last page.
type AlertList struct {
	Items      []Alert   `json:"items"`
	Continue   string    `json:"continue"`
	ServerTime time.Time `json:"server_time"`
}

// ListAlertsOptions filter GET /alerts; zero values do not filter. Start and End select the alerts
// firing during them. Latest answers one item per alert, its newest firing, and Status then filters
// on that firing. Fingerprint may be a prefix of at least 16 digits.
type ListAlertsOptions struct {
	Latest    bool
	Status    string
	Severity  string
	Source    string
	AlertName string
	Node      string
	// Workload is the SaFE id, the SaFE uid or the object's uid, as for GetWorkload; the alerts of the
	// workload it resolves to are listed.
	Workload    string
	Fingerprint string
	Start       time.Time
	End         time.Time
	Limit       int
	Continue    string
}

// Kinds of log search.
const (
	LogKindContainer = "container"
	LogKindKernel    = "kernel"
	LogKindEvent     = "event"
	LogKindService   = "service"
	LogKindProcess   = "process"
)

// LogSearchRequest is a _search body over one kind of log between Start and End.
type LogSearchRequest struct {
	Kind  string          `json:"kind"`
	Start time.Time       `json:"start"`
	End   time.Time       `json:"end"`
	Body  json.RawMessage `json:"body"`
}

// LogSearchResponse is OpenSearch's _search answer in Result, with the range and the indices that
// were searched; Start is later than asked when the range was longer than the kind allows.
type LogSearchResponse struct {
	Kind       string          `json:"kind"`
	Start      time.Time       `json:"start"`
	End        time.Time       `json:"end"`
	Indices    []string        `json:"indices"`
	Result     json.RawMessage `json:"result"`
	ServerTime time.Time       `json:"server_time"`
}

// Status of a retention entry.
const (
	RetentionOK          = "ok"
	RetentionUnavailable = "unavailable"
	RetentionNotChecked  = "not_checked"
)

// RetentionItem is how long one data class is kept and its earliest data. Retention is empty for
// data kept until deleted.
type RetentionItem struct {
	Class            string     `json:"class"`
	Store            string     `json:"store"`
	Retention        string     `json:"retention"`
	RetentionSeconds int64      `json:"retention_seconds"`
	Earliest         *time.Time `json:"earliest,omitempty"`
	Status           string     `json:"status"`
	Error            string     `json:"error,omitempty"`
	// Nodes is, for process_logs, the nodes that wrote process records within the retention; nil when they could not
	// be read, or only in part.
	Nodes *ProcessNodes `json:"nodes,omitempty"`
}

// ProcessNodes are the nodes that wrote process records: when each last did, and what it dropped at the export's
// per-minute cap over Window. A node missing from Items wrote nothing within the retention.
type ProcessNodes struct {
	Window string            `json:"window"`
	Items  []ProcessNodeItem `json:"items"`
}

// ProcessNodeItem is one node of ProcessNodes.
type ProcessNodeItem struct {
	Node          string     `json:"node"`
	LastRecordAt  time.Time  `json:"last_record_at"`
	Dropped       int64      `json:"dropped"`
	LastDroppedAt *time.Time `json:"last_dropped_at,omitempty"`
}

// Retention is the answer of GET /retention.
type Retention struct {
	Items      []RetentionItem `json:"items"`
	ServerTime time.Time       `json:"server_time"`
}

// Dimensions of the hourly GPU statistics.
const (
	DimensionCluster   = "cluster"
	DimensionWorkspace = "workspace"
	DimensionNamespace = "namespace"
	DimensionNode      = "node"
	DimensionWorkload  = "workload"
)

// LensMeta is the meta object of the answers lens-compat passed to the console as they were.
type LensMeta struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

// HourlyStatsRow is one hour of one dimension value. Utilization is in percent, 0 to 100, and nil
// with NoData set for an hour that had GPUs to measure but no sample.
type HourlyStatsRow struct {
	DimensionValue string    `json:"dimension_value"`
	StatHour       time.Time `json:"stat_hour"`
	AvgUtilization *float64  `json:"avg_utilization"`
	P50Utilization *float64  `json:"p50_utilization"`
	P90Utilization *float64  `json:"p90_utilization"`
	P95Utilization *float64  `json:"p95_utilization"`
	TotalGpus      int       `json:"total_gpus"`
	AllocatedGpus  int       `json:"allocated_gpus"`
	AllocationRate float64   `json:"allocation_rate"`
	TotalGpuHours  float64   `json:"total_gpu_hours"`
	NoData         bool      `json:"no_data"`
}

// HourlyStatsPage is a page of hourly statistics.
type HourlyStatsPage struct {
	Total      int              `json:"total"`
	Page       int              `json:"page"`
	PageSize   int              `json:"page_size"`
	TotalPages int              `json:"total_pages"`
	Data       []HourlyStatsRow `json:"data"`
}

// HourlyStatsResponse is the answer of GET /gpu-aggregation/{dimension}/hourly-stats, the body
// lens-compat's hourly-stats had, which the console reads as data.data.
type HourlyStatsResponse struct {
	Meta       LensMeta        `json:"meta"`
	Data       HourlyStatsPage `json:"data"`
	ServerTime time.Time       `json:"server_time"`
}

// HourlyStatsOptions select the hourly statistics between Start and End, both required. Namespace
// is a workspace id; WorkloadName, the SaFE workload id, selects a workload's hours, narrowed to
// Namespace when it is set; Workspace and Node select the value of their dimension. OrderBy is
// "utilization", "allocated_gpu_count" or the hour; OrderDirection "asc" or newest first.
type HourlyStatsOptions struct {
	Namespace      string
	Workspace      string
	Node           string
	WorkloadName   string
	Start          time.Time
	End            time.Time
	Page           int
	PageSize       int
	OrderBy        string
	OrderDirection string
}

// GPUOverview is the cluster overview the data plane keeps every 5 minutes.
type GPUOverview struct {
	TotalNodes       int       `json:"total_nodes"`
	TotalGpus        int       `json:"total_gpus"`
	AllocatedGpus    int       `json:"allocated_gpus"`
	RunningWorkloads int       `json:"running_workloads"`
	HealthyNodes     int       `json:"healthy_nodes"`
	FaultedNodes     int       `json:"faulted_nodes"`
	AvgUtilization   float64   `json:"avg_utilization"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// GPUOverviewResponse is the answer of GET /gpu-aggregation/overview; Data is nil before the first
// overview.
type GPUOverviewResponse struct {
	Meta       LensMeta     `json:"meta"`
	Data       *GPUOverview `json:"data"`
	ServerTime time.Time    `json:"server_time"`
}

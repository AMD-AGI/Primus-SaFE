/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

type ListFaultRequest struct {
	// The starting offset for the results. default 0
	Offset int `form:"offset" binding:"omitempty,min=0"`
	// The maximum number of returned results. default 100
	Limit int `form:"limit" binding:"omitempty,min=1"`
	// The field to sort results by. default "creation_time"
	SortBy string `form:"sortBy" binding:"omitempty"`
	// Sort order: desc/asc, default desc
	Order string `form:"order" binding:"omitempty,oneof=desc asc"`
	// Filter by node ID (fuzzy match)
	NodeId string `form:"nodeId" binding:"omitempty,max=64"`
	// Filter by monitor ID(from node-agent); multiple IDs comma-separated
	MonitorId string `form:"monitorId" binding:"omitempty"`
	// Filter results by cluster ID
	ClusterId string `form:"clusterId" binding:"omitempty"`
	// If set to true, only return faults that are currently open
	OnlyOpen bool `form:"onlyOpen" binding:"omitempty"`
	// Filter by cluster, as clusterId
	Cluster string `form:"cluster" binding:"omitempty"`
	// Filter by state: Open, Recovering, Resolved, Closed; several comma-separated
	State string `form:"state" binding:"omitempty"`
	// Filter by severity: critical, warning, info; several comma-separated. A fault from before the rules has none
	Severity string `form:"severity" binding:"omitempty"`
	// Filter by the fault rule
	Rule string `form:"rule" binding:"omitempty"`
	// Filter by what the fault is about: Node or Workload
	SubjectKind string `form:"subjectKind" binding:"omitempty,oneof=Node Workload"`
	// Filter by node, by its name in SaFE or on the cluster
	Node string `form:"node" binding:"omitempty"`
	// Filter by workload
	WorkloadId string `form:"workloadId" binding:"omitempty"`
	// Filter by workspace: that of the workload, or the one the node belongs to now
	Workspace string `form:"workspace" binding:"omitempty"`
	// Filter by isolation: Isolated, Observed, Waiting, Released, None; several comma-separated
	Isolation string `form:"isolation" binding:"omitempty"`
	// Filter by whether a signal of the fault is lost
	SignalLost *bool `form:"signalLost" binding:"omitempty"`
	// Only faults that were open at some time between since and until
	Since string `form:"since" binding:"omitempty"`
	Until string `form:"until" binding:"omitempty"`
}

// The states of a fault.
const (
	FaultStateOpen       = "Open"
	FaultStateRecovering = "Recovering"
	FaultStateResolved   = "Resolved"
	FaultStateClosed     = "Closed"
)

// What became of the isolation of a fault's node.
const (
	FaultIsolated          = "Isolated"
	FaultIsolationObserved = "Observed"
	FaultIsolationWaiting  = "Waiting"
	FaultIsolationReleased = "Released"
	FaultIsolationNone     = "None"
)

type ListFaultResponse struct {
	// TotalCount indicates the total number of faults, not limited by pagination.
	TotalCount int                 `json:"totalCount"`
	Items      []FaultResponseItem `json:"items"`
}

type FaultResponseItem struct {
	// The uniq ID of fault
	ID string `json:"id"`
	// The node ID related to this fault
	NodeId string `json:"nodeId"`
	// The ID used by NodeAgent for monitoring.
	MonitorId string `json:"monitorId"`
	// Fault message
	Message string `json:"message"`
	// The action taken on the fault, e.g. taint
	Action string `json:"action"`
	// The status of fault, including Succeeded/Failed
	Phase string `json:"phase"`
	// The cluster ID
	ClusterId string `json:"clusterId"`
	// The creation time of fault. (RFC3339Short, e.g. "2025-07-08T10:31:46")
	CreationTime string `json:"creationTime"`
	// The deletion time of fault. (RFC3339Short, e.g. "2025-07-08T10:31:46")
	DeletionTime string `json:"deletionTime"`

	Cluster string `json:"cluster"`
	// The fault rule and its severity; empty for a fault from before the rules
	Rule     string       `json:"rule"`
	Severity string       `json:"severity"`
	Subject  AlertSubject `json:"subject"`
	State    string       `json:"state"`
	// Whether a signal is not reported any more, which is not a recovery
	SignalLost bool `json:"signalLost"`
	// Since when every signal has been gone, while the fault is recovering
	RecoveringSince string `json:"recoveringSince"`
	Isolation       string `json:"isolation"`
	// The number of workloads on the node when the fault began
	AffectedWorkloadCount int    `json:"affectedWorkloadCount"`
	StartTime             string `json:"startTime"`
	EndTime               string `json:"endTime"`
	// Recovered, Stopped, RuleDisabled or WorkloadEnded; empty while the fault has not ended
	EndReason string   `json:"endReason"`
	Silenced  bool     `json:"silenced"`
	Silences  []string `json:"silences"`
}

// FaultSignalItem is a signal that has held during a fault.
type FaultSignalItem struct {
	Source    string `json:"source"`
	Kind      string `json:"kind"`
	Active    bool   `json:"active"`
	Lost      bool   `json:"lost"`
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
	Message   string `json:"message"`
	// Labels are those of its alert, for administrators
	Labels map[string]string `json:"labels,omitempty"`
	// History is the latest 50 times it began and ended, newest first; left out when the data plane cannot be read
	History            []AlertEvent `json:"history,omitempty"`
	HistoryUnavailable bool         `json:"historyUnavailable,omitempty"`
}

// What the owner of an affected workload was told, besides the notices of the deliveries (StillRunning, EndedByPlatform and
// FailedOnNode).
const (
	// OwnerNoticePending: it is not known yet what became of the workload.
	OwnerNoticePending = "Pending"
	// OwnerNoticeNotNeeded: the workload had moved or ended, or its owner is not told of its kind.
	OwnerNoticeNotNeeded = "NotNeeded"
	// OwnerNoticeOptedOut: the owner does not take such notices.
	OwnerNoticeOptedOut = "OptedOut"
)

// AffectedWorkload is a workload that was on the node when the fault began.
type AffectedWorkload struct {
	WorkloadID   string `json:"workloadId"`
	WorkloadKind string `json:"workloadKind"`
	Workspace    string `json:"workspace"`
	Owner        string `json:"owner"`
	// Empty while the notifications of the faults are off, or the rule does not tell the owners
	OwnerNotice     string `json:"ownerNotice"`
	OwnerNoticeTime string `json:"ownerNoticeTime"`
}

type FaultDetail struct {
	FaultResponseItem
	Signals  []FaultSignalItem `json:"signals"`
	CheckIds []string          `json:"checkIds"`
	// The signal the node is isolated for, or would be; else why it is not: LightSignal, NotRequested or VirtualNode
	IsolationReason   string                     `json:"isolationReason"`
	IsolationTime     string                     `json:"isolationTime"`
	ReleaseTime       string                     `json:"releaseTime"`
	FailureCause      string                     `json:"failureCause"`
	AffectedWorkloads []AffectedWorkload         `json:"affectedWorkloads"`
	RecoverAfter      string                     `json:"recoverAfter"`
	StoppedBy         string                     `json:"stoppedBy"`
	StoppedTime       string                     `json:"stoppedTime"`
	SilenceLabels     map[string]string          `json:"silenceLabels"`
	Deliveries        []NotificationDeliveryItem `json:"deliveries,omitempty"`
}

// FaultSummaryResponse counts the faults that have not ended.
type FaultSummaryResponse struct {
	Open       map[string]int `json:"open"`
	Recovering map[string]int `json:"recovering"`
	Isolation  map[string]int `json:"isolation"`
	SignalLost int            `json:"signalLost"`
	Silenced   int            `json:"silenced"`
	// Clusters is for administrators
	Clusters []FaultClusterSummary `json:"clusters,omitempty"`
}

type FaultClusterSummary struct {
	Cluster string `json:"cluster"`
	// The nodes something keeps new workloads off, by hand too, and how many the rules may isolate
	IsolatedNodes  int  `json:"isolatedNodes"`
	IsolationLimit int  `json:"isolationLimit"`
	SignalLost     bool `json:"signalLost"`
}

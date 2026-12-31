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
	// Filter by source: condition (the node checks) or alert
	Source string `form:"source" binding:"omitempty,oneof=condition alert"`
	// Filter by state: Open, Recovering, Resolved, Closed; several comma-separated
	State string `form:"state" binding:"omitempty"`
	// Filter by severity: critical, warning, info; several comma-separated. Only faults from alerts have one
	Severity string `form:"severity" binding:"omitempty"`
	// Filter by the alert rule whose alerts made the fault
	Rule string `form:"rule" binding:"omitempty"`
}

// The sources and states of a fault.
const (
	FaultSourceCondition = "condition"

	FaultStateOpen       = "Open"
	FaultStateRecovering = "Recovering"
	FaultStateResolved   = "Resolved"
	FaultStateClosed     = "Closed"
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
	// condition for a fault of the node checks, alert for one an alert rule's alerts made
	Source string `json:"source"`
	// The alert rule and its severity; empty for a condition fault
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	// Open, Recovering (its alerts resolved, for less than 5 minutes), Resolved, or Closed (stopped by a person)
	State string `json:"state"`
	// Whether this fault isolates its node now
	Isolated bool `json:"isolated"`
	// Why an alert fault does not isolate its node: NoAction, HourlyLimit, ClusterLimit, VirtualNode or Stopped
	NotIsolatedReason string `json:"notIsolatedReason"`
	// The number of alerts of an alert fault
	AlertCount int `json:"alertCount"`
}

// FaultAlertItem is an alert of a fault. Stale says that it is over only because its source stopped reporting it, so
// the fault stays.
type FaultAlertItem struct {
	AlertID  string  `json:"alertId"`
	StartsAt string  `json:"startsAt"`
	EndsAt   *string `json:"endsAt"`
	Stale    bool    `json:"stale,omitempty"`
}

type FaultDetail struct {
	FaultResponseItem
	// At most 50 alerts; alertCount counts the others too
	Alerts []FaultAlertItem `json:"alerts"`
	// Whether the isolation ends with the alerts, or stays until the fault is stopped
	AutoRepair bool `json:"autoRepair"`
	// Since when every alert has been resolved, empty while one is not
	RecoveringSince string `json:"recoveringSince"`
	StoppedBy       string `json:"stoppedBy"`
	StoppedTime     string `json:"stoppedTime"`
}

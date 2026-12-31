/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
)

// AlertRuleSpec is the body of POST and PUT /alert-rules: an AlertRule's spec and its name.
type AlertRuleSpec struct {
	Name         string                  `json:"name"`
	Type         v1.AlertRuleType        `json:"type"`
	Description  string                  `json:"description"`
	Severity     v1.AlertSeverity        `json:"severity"`
	Clusters     v1.SuiteClusterSelector `json:"clusters"`
	Metric       *AlertRuleMetric        `json:"metric,omitempty"`
	Log          *AlertRuleLog           `json:"log,omitempty"`
	Outcome      *AlertRuleOutcome       `json:"outcome,omitempty"`
	Workloads    *v1.RuleWorkloads       `json:"workloads"`
	Subject      *v1.AlertRuleSubject    `json:"subject,omitempty"`
	Labels       map[string]string       `json:"labels,omitempty"`
	Annotations  map[string]string       `json:"annotations,omitempty"`
	Notification *v1.AlertNotification   `json:"notification,omitempty"`
	Disabled     bool                    `json:"disabled"`
	// Overrides left out of a PUT stay as they are.
	Overrides *[]AlertRuleOverride `json:"overrides,omitempty"`
	// Generation is the generation of the spec the item was read at. A PUT that carries it is refused with 409 when
	// the spec changed since; the controller's writes of the status do not change it. One without it replaces the
	// rule whatever its generation.
	Generation int64 `json:"generation,omitempty"`
}

// AlertRuleMetric is a metric rule's block, with its durations as Go durations ("1m").
type AlertRuleMetric struct {
	Expr          string `json:"expr"`
	For           string `json:"for,omitempty"`
	KeepFiringFor string `json:"keepFiringFor,omitempty"`
}

// AlertRuleLog is a log rule's block.
type AlertRuleLog struct {
	Source      v1.LogRuleSource  `json:"source"`
	Pattern     string            `json:"pattern"`
	PatternType v1.LogPatternType `json:"patternType,omitempty"`
	TargetField string            `json:"targetField,omitempty"`
	Threshold   int32             `json:"threshold,omitempty"`
	Window      string            `json:"window"`
}

// AlertRuleOutcome is the block of a rule that counts how workloads end; Ratio is null when the share does not matter.
type AlertRuleOutcome struct {
	Causes    []v1.OutcomeCause `json:"causes"`
	Window    string            `json:"window"`
	Threshold int32             `json:"threshold"`
	Ratio     *float64          `json:"ratio"`
}

// AlertRuleOverride changes a rule on some clusters, every one when Clusters is empty.
type AlertRuleOverride struct {
	Clusters  []string         `json:"clusters"`
	Disabled  *bool            `json:"disabled,omitempty"`
	Severity  v1.AlertSeverity `json:"severity,omitempty"`
	For       string           `json:"for,omitempty"`
	Threshold *int32           `json:"threshold,omitempty"`
	Channels  []string         `json:"channels,omitempty"`
}

// AlertRuleOverridesRequest is the body of PUT /alert-rules/{name}/overrides: all of them, none to take them away.
type AlertRuleOverridesRequest struct {
	Overrides []AlertRuleOverride `json:"overrides"`
}

// AlertRuleItem is a rule with its rendering into the clusters. Of a built-in one only the overrides can be changed.
type AlertRuleItem struct {
	AlertRuleSpec
	Builtin       bool                     `json:"builtin"`
	ClusterCount  int                      `json:"clusterCount"`
	SyncedCount   int                      `json:"syncedCount"`
	ClusterStatus []AlertRuleClusterStatus `json:"clusterStatus"`
	CreationTime  string                   `json:"creationTime"`
}

type AlertRuleClusterStatus struct {
	v1.AlertRuleClusterStatus
	// HasData is null while it is not known.
	HasData *bool `json:"hasData"`
}

type ListAlertRuleResponse struct {
	TotalCount int             `json:"totalCount"`
	Items      []AlertRuleItem `json:"items"`
}

// ValidateAlertRuleRequest is a rule to check, and for a log rule a sample its pattern should match.
type ValidateAlertRuleRequest struct {
	AlertRuleSpec
	Sample *string `json:"sample,omitempty"`
}

// ValidateAlertRuleResponse says what is wrong with a rule: Errors in words, FieldErrors with the field of each.
type ValidateAlertRuleResponse struct {
	Valid         bool                  `json:"valid"`
	Errors        []string              `json:"errors"`
	FieldErrors   []apiutils.FieldError `json:"fieldErrors"`
	SampleMatched *bool                 `json:"sampleMatched,omitempty"`
}

// AlertSilenceRequest is the body of POST /alert-silences.
type AlertSilenceRequest struct {
	Name     string            `json:"name"`
	Matchers []v1.AlertMatcher `json:"matchers"`
	StartsAt string            `json:"startsAt"`
	EndsAt   string            `json:"endsAt"`
	Comment  string            `json:"comment,omitempty"`
}

// AlertSilenceItem is a silence; State is pending, active or expired.
type AlertSilenceItem struct {
	Name         string            `json:"name"`
	Matchers     []v1.AlertMatcher `json:"matchers"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	Comment      string            `json:"comment"`
	State        string            `json:"state"`
	CreatedBy    string            `json:"createdBy"`
	CreationTime string            `json:"creationTime"`
}

type ListAlertSilenceResponse struct {
	TotalCount int                `json:"totalCount"`
	Items      []AlertSilenceItem `json:"items"`
	// UnavailableClusters, for a member, are the clusters whose alerts could not be read, so the silences acting on
	// them may be missing from the list.
	UnavailableClusters []UnavailableCluster `json:"unavailableClusters,omitempty"`
	// TruncatedClusters, for a member, are the clusters whose alerts were read only in part, so the silences acting
	// on the older ones may be missing.
	TruncatedClusters []string `json:"truncatedClusters,omitempty"`
}

// NotificationChannelRequest is the body of POST and PUT /notification-channels. URL is the address of a Teams or
// webhook channel; on PUT it is kept when left out.
type NotificationChannelRequest struct {
	Name            string                     `json:"name"`
	Type            v1.NotificationChannelType `json:"type"`
	URL             string                     `json:"url,omitempty"`
	Recipients      []string                   `json:"recipients,omitempty"`
	DefaultTemplate string                     `json:"defaultTemplate,omitempty"`
	Disabled        bool                       `json:"disabled"`
	// Default makes the channel one of those the alerts of no AlertRule go to; left out, a PUT keeps it as it is.
	Default *bool `json:"default,omitempty"`
	// ResourceVersion, on a PUT, refuses the change with 409 when the channel changed since it was read.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// NotificationChannelItem is a channel, without its address: URLSet says one is set, and URLUnreadable that its
// Secret could not be read, so whether one is set is not known.
type NotificationChannelItem struct {
	Name            string                     `json:"name"`
	Type            v1.NotificationChannelType `json:"type"`
	URLSet          bool                       `json:"urlSet"`
	URLUnreadable   bool                       `json:"urlUnreadable,omitempty"`
	Recipients      []string                   `json:"recipients,omitempty"`
	DefaultTemplate string                     `json:"defaultTemplate"`
	Disabled        bool                       `json:"disabled"`
	Default         bool                       `json:"default"`
	References      []string                   `json:"references"`
	CreationTime    string                     `json:"creationTime"`
	ResourceVersion string                     `json:"resourceVersion"`
}

type ListNotificationChannelResponse struct {
	TotalCount int                       `json:"totalCount"`
	Items      []NotificationChannelItem `json:"items"`
}

// TestNotificationChannelResponse is the outcome of a test message.
type TestNotificationChannelResponse struct {
	Delivered  bool   `json:"delivered"`
	StatusCode int    `json:"statusCode"`
	Error      string `json:"error"`
}

// NotificationTemplateRequest is the body of POST and PUT /notification-templates.
type NotificationTemplateRequest struct {
	Name        string                        `json:"name"`
	ChannelType v1.NotificationChannelType    `json:"channelType"`
	Format      v1.NotificationTemplateFormat `json:"format,omitempty"`
	Body        string                        `json:"body"`
	// ResourceVersion, on a PUT, refuses the change with 409 when the template changed since it was read.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

type NotificationTemplateItem struct {
	NotificationTemplateRequest
	References   []string `json:"references"`
	CreationTime string   `json:"creationTime"`
}

type ListNotificationTemplateResponse struct {
	TotalCount int                        `json:"totalCount"`
	Items      []NotificationTemplateItem `json:"items"`
}

// PreviewNotificationTemplateRequest is a template to render, not saved, with the fields of the sample alert to
// change.
type PreviewNotificationTemplateRequest struct {
	ChannelType v1.NotificationChannelType    `json:"channelType"`
	Format      v1.NotificationTemplateFormat `json:"format,omitempty"`
	Body        string                        `json:"body"`
	Alert       map[string]string             `json:"alert,omitempty"`
}

type PreviewNotificationTemplateResponse struct {
	Rendered string   `json:"rendered"`
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
}

// NotificationDeliveryItem is one notification of an alert, or a test message, to one destination.
type NotificationDeliveryItem struct {
	ID         string `json:"id"`
	AlertID    string `json:"alertId"`
	Kind       string `json:"kind"`
	Channel    string `json:"channel"`
	Recipient  string `json:"recipient"`
	State      string `json:"state"`
	Status     string `json:"status"`
	StatusCode int    `json:"statusCode"`
	Attempts   int    `json:"attempts"`
	Error      string `json:"error"`
	Time       string `json:"time"`
	// MergedAlerts are the alerts a merged notification told of, its own first; MergedInto is, for a delivery of
	// status merged, the alert whose notification told of this one.
	MergedAlerts []string `json:"mergedAlerts,omitempty"`
	MergedInto   string   `json:"mergedInto,omitempty"`
	// FaultID is the fault a delivery of kind fault is about, which has no alertId; WorkloadID and Notice are, for one to the
	// owner of a workload, the workload and what the owner is told
	FaultID    string `json:"faultId,omitempty"`
	WorkloadID string `json:"workloadId,omitempty"`
	Notice     string `json:"notice,omitempty"`
}

type ListNotificationDeliveryResponse struct {
	TotalCount int                        `json:"totalCount"`
	Items      []NotificationDeliveryItem `json:"items"`
}

// AlertSubject is what an alert is about. A workload's carries its SaFE id, kind and workspace when SaFE knows it.
type AlertSubject struct {
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	Cluster      string `json:"cluster"`
	WorkloadID   string `json:"workloadId,omitempty"`
	WorkloadKind string `json:"workloadKind,omitempty"`
	Workspace    string `json:"workspace,omitempty"`
	// Owner is the user a SaFE workload belongs to. It decides who sees the alert and is not in the answer.
	Owner string `json:"-"`
}

// AlertItem is an alert of a data plane, identified by its cluster and fingerprint, as its newest firing shows it.
type AlertItem struct {
	ID          string       `json:"id"`
	Cluster     string       `json:"cluster"`
	Fingerprint string       `json:"fingerprint"`
	Rule        string       `json:"rule"`
	Name        string       `json:"name"`
	Severity    string       `json:"severity"`
	State       string       `json:"state"`
	Silenced    bool         `json:"silenced"`
	Silences    []string     `json:"silences"`
	Subject     AlertSubject `json:"subject"`
	Summary     string       `json:"summary"`
	StartsAt    string       `json:"startsAt"`
	LastSeenAt  string       `json:"lastSeenAt"`
	EndsAt      *string      `json:"endsAt"`
	Count       int          `json:"count"`
}

// UnavailableCluster is a cluster whose alerts could not be read, and why.
type UnavailableCluster struct {
	Cluster    string `json:"cluster"`
	ErrorCode  string `json:"errorCode"`
	Store      string `json:"store,omitempty"`
	RetryAfter int    `json:"retryAfter,omitempty"`
}

type ListAlertResponse struct {
	TotalCount          int                  `json:"totalCount"`
	Items               []AlertItem          `json:"items"`
	UnavailableClusters []UnavailableCluster `json:"unavailableClusters"`
	// TruncatedClusters have more alerts in the range than are read from one cluster (5000): the newest are listed,
	// and totalCount counts only those.
	TruncatedClusters []string `json:"truncatedClusters,omitempty"`
}

// AlertEvent is one firing or resolving of an alert.
type AlertEvent struct {
	State string `json:"state"`
	Time  string `json:"time"`
}

type AlertDetail struct {
	AlertItem
	Labels      map[string]string          `json:"labels"`
	Annotations map[string]string          `json:"annotations"`
	Events      []AlertEvent               `json:"events"`
	Deliveries  []NotificationDeliveryItem `json:"deliveries"`
}

// AlertSummaryResponse counts the alerts by state and severity.
// AlertSummaryResponse counts by state and severity: critical, warning, info, and other for any other severity.
type AlertSummaryResponse struct {
	Firing              map[string]int       `json:"firing"`
	Resolved            map[string]int       `json:"resolved"`
	Silenced            int                  `json:"silenced"`
	UnavailableClusters []UnavailableCluster `json:"unavailableClusters"`
	TruncatedClusters   []string             `json:"truncatedClusters,omitempty"`
}

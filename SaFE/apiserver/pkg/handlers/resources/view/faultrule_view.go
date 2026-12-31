/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

// FaultRuleSpec is the body of POST and PUT /fault-rules: a FaultRule's spec and its name, with Go durations ("5m").
type FaultRuleSpec struct {
	Name         string                  `json:"name"`
	Description  string                  `json:"description"`
	Disabled     bool                    `json:"disabled"`
	Severity     v1.AlertSeverity        `json:"severity"`
	Clusters     v1.SuiteClusterSelector `json:"clusters"`
	Subject      v1.FaultRuleSubject     `json:"subject"`
	Workloads    *v1.RuleWorkloads       `json:"workloads"`
	Sources      []FaultRuleSource       `json:"sources"`
	RecoverAfter string                  `json:"recoverAfter"`
	Notification *FaultRuleNotification  `json:"notification"`
	// ID names the node's taint; the rule's name when empty.
	ID string `json:"id,omitempty"`
	// Overrides left out of a PUT stay as they are.
	Overrides *[]FaultRuleOverride `json:"overrides,omitempty"`
	// Generation is as in AlertRuleSpec: a PUT that carries it is refused with 409 when the spec changed since.
	Generation int64 `json:"generation,omitempty"`
}

type FaultRuleSource struct {
	Name          string                  `json:"name"`
	Metric        *AlertRuleMetric        `json:"metric,omitempty"`
	Log           *AlertRuleLog           `json:"log,omitempty"`
	NodeCondition *FaultRuleNodeCondition `json:"nodeCondition,omitempty"`
	FailureCause  *v1.FailureCauseSource  `json:"failureCause,omitempty"`
	Action        v1.FaultAction          `json:"action"`
	Observe       bool                    `json:"observe"`
}

type FaultRuleNodeCondition struct {
	Type   string   `json:"type,omitempty"`
	Status []string `json:"status,omitempty"`
	Check  string   `json:"check,omitempty"`
	For    string   `json:"for,omitempty"`
}

type FaultRuleNotification struct {
	// Channels are the default channels when empty.
	Channels []string `json:"channels"`
	// DefaultChannels, true when left out, is whether the default channels are told then.
	DefaultChannels *bool  `json:"defaultChannels"`
	Template        string `json:"template"`
	Owners          bool   `json:"owners"`
	After           string `json:"after"`
	// Silent tells nobody.
	Silent bool `json:"silent"`
}

// FaultRuleOverride changes a rule on some clusters, every one when Clusters is empty.
type FaultRuleOverride struct {
	Clusters     []string                  `json:"clusters"`
	Disabled     *bool                     `json:"disabled,omitempty"`
	Severity     v1.AlertSeverity          `json:"severity,omitempty"`
	RecoverAfter string                    `json:"recoverAfter,omitempty"`
	Channels     []string                  `json:"channels,omitempty"`
	Sources      []FaultRuleSourceOverride `json:"sources,omitempty"`
}

type FaultRuleSourceOverride struct {
	Name      string `json:"name"`
	Observe   *bool  `json:"observe,omitempty"`
	For       string `json:"for,omitempty"`
	Threshold *int32 `json:"threshold,omitempty"`
}

// FaultRuleOverridesRequest is the body of PUT /fault-rules/{name}/overrides: all of them, none to take them away.
type FaultRuleOverridesRequest struct {
	Overrides []FaultRuleOverride `json:"overrides"`
}

// FaultRuleItem is a rule with its rendering into the clusters and its open faults.
type FaultRuleItem struct {
	FaultRuleSpec
	Builtin      bool   `json:"builtin"`
	CreationTime string `json:"creationTime"`
	// ClusterStatus is empty for a rule judged in the management plane only.
	ClusterStatus         []FaultRuleClusterStatus `json:"clusterStatus"`
	SignalsWithoutSubject int                      `json:"signalsWithoutSubject"`
	// FaultsNotRecorded is above 0 when the rule has as many open faults on a cluster as it may, so it is probably wrong.
	FaultsNotRecorded int `json:"faultsNotRecorded"`
	OpenFaults        int `json:"openFaults"`
	IsolatedNodes     int `json:"isolatedNodes"`
}

type FaultRuleClusterStatus struct {
	Name    string `json:"name"`
	Synced  bool   `json:"synced"`
	Message string `json:"message"`
	// HasData is null while it is not known.
	HasData *bool `json:"hasData"`
}

type ListFaultRuleResponse struct {
	TotalCount int             `json:"totalCount"`
	Items      []FaultRuleItem `json:"items"`
}

type ValidateFaultRuleResponse struct {
	Valid  bool                  `json:"valid"`
	Errors []apiutils.FieldError `json:"errors"`
}

// FaultRuleOptions are the fixed choices of the forms of fault and alert rules.
type FaultRuleOptions struct {
	Severities     []v1.AlertSeverity       `json:"severities"`
	SubjectKinds   []v1.FaultSubjectKind    `json:"subjectKinds"`
	Actions        []v1.FaultAction         `json:"actions"`
	NodeConditions []NodeConditionOption    `json:"nodeConditions"`
	NodeChecks     []commonfaults.NodeCheck `json:"nodeChecks"`
	FailureCauses  []v1.FailureCause        `json:"failureCauses"`
	// OutcomeCauses are those of an alert rule that counts how workloads end.
	OutcomeCauses  []v1.OutcomeCause     `json:"outcomeCauses"`
	LogSources     []LogSourceOption     `json:"logSources"`
	WorkloadScopes []WorkloadScopeOption `json:"workloadScopes"`
}

type NodeConditionOption struct {
	Type     string   `json:"type"`
	Statuses []string `json:"statuses"`
}

type LogSourceOption struct {
	Source v1.LogRuleSource `json:"source"`
	Fields []string         `json:"fields"`
}

type WorkloadScopeOption struct {
	Scope string   `json:"scope"`
	Kinds []string `json:"kinds"`
}

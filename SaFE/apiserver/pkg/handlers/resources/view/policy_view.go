/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// PolicyResponse is one Policy.
type PolicyResponse struct {
	Name            string    `json:"name"`
	ResourceVersion string    `json:"resourceVersion"`
	CreationTime    time.Time `json:"creationTime"`
	// Empty means every workload kind.
	WorkloadKinds []string       `json:"workloadKinds,omitempty"`
	Rules         v1.PolicyRules `json:"rules"`
}

// ListPolicyResponse is every Policy.
type ListPolicyResponse struct {
	Items []PolicyResponse `json:"items"`
}

// PutPolicyRequest writes a whole Policy. ResourceVersion is required to update
// one that exists and must be empty to create one.
type PutPolicyRequest struct {
	ResourceVersion string         `json:"resourceVersion,omitempty"`
	WorkloadKinds   []string       `json:"workloadKinds,omitempty"`
	Rules           v1.PolicyRules `json:"rules"`
}

// NewPolicyResponse copies a Policy into the API response.
func NewPolicyResponse(p *v1.Policy) PolicyResponse {
	return PolicyResponse{
		Name:            p.Name,
		ResourceVersion: p.ResourceVersion,
		CreationTime:    p.CreationTimestamp.Time,
		WorkloadKinds:   p.Spec.WorkloadKinds,
		Rules:           p.Spec.Rules,
	}
}

// PolicyConfigResponse is one PolicyConfig.
type PolicyConfigResponse struct {
	Name            string             `json:"name"`
	ResourceVersion string             `json:"resourceVersion"`
	CreationTime    time.Time          `json:"creationTime"`
	Target          v1.PolicyTarget    `json:"target"`
	AllOf           *v1.PolicyBindings `json:"allOf,omitempty"`
	OneOf           *v1.PolicyBindings `json:"oneOf,omitempty"`
	// The migration mark of a workspace config, e.g. a:2026-12-15T08:00:00Z.
	MigratedAt string `json:"migratedAt,omitempty"`
}

// ListPolicyConfigResponse is every PolicyConfig that matches the filter.
type ListPolicyConfigResponse struct {
	Items []PolicyConfigResponse `json:"items"`
}

// PutPolicyConfigRequest writes a whole PolicyConfig. ResourceVersion is required
// to update one that exists and must be empty to create one.
type PutPolicyConfigRequest struct {
	ResourceVersion string             `json:"resourceVersion,omitempty"`
	Target          v1.PolicyTarget    `json:"target"`
	AllOf           *v1.PolicyBindings `json:"allOf,omitempty"`
	OneOf           *v1.PolicyBindings `json:"oneOf,omitempty"`
}

// NewPolicyConfigResponse copies a PolicyConfig into the API response.
func NewPolicyConfigResponse(c *v1.PolicyConfig) PolicyConfigResponse {
	return PolicyConfigResponse{
		Name:            c.Name,
		ResourceVersion: c.ResourceVersion,
		CreationTime:    c.CreationTimestamp.Time,
		Target:          c.Spec.Target,
		AllOf:           c.Spec.AllOf,
		OneOf:           c.Spec.OneOf,
		MigratedAt:      v1.GetAnnotation(c, v1.PolicyMigratedAtAnnotation),
	}
}

// PolicyBindingRequest binds or unbinds one policy in a config.
type PolicyBindingRequest struct {
	// allOf or oneOf.
	Set string `json:"set"`
	// default, team or user.
	Level string `json:"level"`
	// The team id or user id; empty for default.
	Key    string `json:"key,omitempty"`
	Policy string `json:"policy"`
}

// EffectivePolicyResponse is what applies to one user's workloads of one kind in a workspace.
type EffectivePolicyResponse struct {
	Workspace      string              `json:"workspace"`
	Cluster        string              `json:"cluster"`
	WorkloadKind   string              `json:"workloadKind"`
	User           string              `json:"user"`
	Teams          []string            `json:"teams"`
	Config         EffectiveConfig     `json:"config"`
	Matched        []MatchedPolicy     `json:"matched"`
	Missing        []string            `json:"missing,omitempty"`
	LowUtilization EffectiveLowUtil    `json:"lowUtilization"`
	IdleTime       EffectiveIdleTime   `json:"idleTime"`
	MaxRuntime     EffectiveMaxRuntime `json:"maxRuntime"`
	// Absent when no policy sets it.
	WorkloadMaxNodes *EffectiveWorkloadMaxNodes `json:"workloadMaxNodes,omitempty"`
	// Absent when nothing limits the user's resources.
	Quota *EffectiveQuota `json:"quota,omitempty"`
}

const (
	QuotaFromPolicy = "policy"
	QuotaFromQos    = "qos"
)

// EffectiveQuota is what the user's requests are checked against and where it comes from: the
// policies, or the qos of the workspace and the user's own qos in it before the workspace's
// quotas move into its config. A request that fits one ceiling of OneOf passes; otherwise it
// must fit every ceiling of Users and every total of Teams.
type EffectiveQuota struct {
	Source string       `json:"source"`
	Users  []QuotaValue `json:"users"`
	Teams  []QuotaValue `json:"teams"`
	OneOf  []QuotaValue `json:"oneOf"`
}

// QuotaValue is one ceiling, with the policy it comes from when Source is policy, and the team
// of a team total.
type QuotaValue struct {
	Policy string         `json:"policy,omitempty"`
	Level  string         `json:"level,omitempty"`
	Team   string         `json:"team,omitempty"`
	Value  v1.ResourceCap `json:"value"`
}

// EffectiveWorkloadMaxNodes is the ceiling of the nodes one workload takes and the policy it
// comes from.
type EffectiveWorkloadMaxNodes struct {
	Nodes  int    `json:"nodes"`
	Policy string `json:"policy"`
}

// EffectiveConfig names the config that applies. Name is empty for the legacy fields and none.
type EffectiveConfig struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// MatchedPolicy is one policy that matches, with where it is bound.
type MatchedPolicy struct {
	Policy string `json:"policy"`
	Set    string `json:"set"`
	// default, team:<id> or user.
	Level string `json:"level"`
}

// EffectiveLowUtil is the low utilization rules that decide the workloads. Both lists are empty
// when the workloads are not checked.
type EffectiveLowUtil struct {
	AllOf  []LowUtilPolicyValue `json:"allOf"`
	OneOf  []LowUtilPolicyValue `json:"oneOf"`
	Exempt *LowUtilExempt       `json:"exempt,omitempty"`
}

// LowUtilPolicyValue is the low utilization rule of one policy.
type LowUtilPolicyValue struct {
	Policy string                  `json:"policy"`
	Level  string                  `json:"level"`
	Value  v1.LowUtilizationPolicy `json:"value"`
}

// LowUtilExempt tells that the user's workloads are not checked whatever the rules say.
type LowUtilExempt struct {
	User bool `json:"user"`
	// important or manager.
	Reason string `json:"reason"`
}

const (
	MaxRuntimeFromPolicy = "policy"
	MaxRuntimeFromQos    = "qos"
)

// EffectiveMaxRuntime is the timeout ceiling and where it comes from: a Policy, or the qos of
// the workspace before its timeout ceilings move into its config. Seconds is 0 when there is no
// ceiling; the Policy is then the one that lifts it, if any.
type EffectiveMaxRuntime struct {
	Seconds int    `json:"seconds"`
	Source  string `json:"source"`
	Policy  string `json:"policy"`
}

// EffectiveIdleTime is the sandbox idle timeout and the policy it comes from. Value is empty
// when there is none.
type EffectiveIdleTime struct {
	Value  string `json:"value"`
	Policy string `json:"policy"`
}

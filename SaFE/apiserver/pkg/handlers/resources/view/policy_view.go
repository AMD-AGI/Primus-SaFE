/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// PolicyLabelKeys are the labels of a Policy the API reads and writes.
var PolicyLabelKeys = []string{
	v1.PolicyTypeLabel, v1.PolicyTierNameLabel, v1.PolicyTierOrderLabel, v1.PolicyTierClusterLabel,
	v1.PolicyPrivilegeGrantableLabel, v1.PolicyWorkspaceLabel, v1.PolicyUserLabel,
}

// PolicyAnnotationKeys are the annotations of a Policy the API reads and writes.
var PolicyAnnotationKeys = []string{v1.PolicyDisplayNameAnnotation, v1.PolicyTierGenerationAnnotation}

// PolicyResponse is one Policy.
type PolicyResponse struct {
	Name            string    `json:"name"`
	ResourceVersion string    `json:"resourceVersion"`
	Generation      int64     `json:"generation"`
	CreationTime    time.Time `json:"creationTime"`
	// Empty means every workload kind.
	WorkloadKinds []string            `json:"workloadKinds,omitempty"`
	Rules         v1.PolicyRules      `json:"rules"`
	Tier          *v1.PolicyTier      `json:"tier,omitempty"`
	Privilege     *v1.PolicyPrivilege `json:"privilege,omitempty"`
	// The labels and annotations of PolicyLabelKeys and PolicyAnnotationKeys the policy has.
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// The number of places configs bind the policy at. Only set in lists.
	References *int `json:"references,omitempty"`
}

// ListPolicyResponse is every Policy that matches the filter.
type ListPolicyResponse struct {
	Items []PolicyResponse `json:"items"`
}

// PutPolicyRequest writes a whole Policy. ResourceVersion is required to update
// one that exists and must be empty to create one.
type PutPolicyRequest struct {
	ResourceVersion string              `json:"resourceVersion,omitempty"`
	WorkloadKinds   []string            `json:"workloadKinds,omitempty"`
	Rules           v1.PolicyRules      `json:"rules"`
	Tier            *v1.PolicyTier      `json:"tier,omitempty"`
	Privilege       *v1.PolicyPrivilege `json:"privilege,omitempty"`
	// Labels of PolicyLabelKeys. Nil keeps the display labels the policy has. The type and tier name
	// labels follow the spec and the owner labels are written by the platform, whatever is sent.
	Labels map[string]string `json:"labels,omitempty"`
	// Annotations of PolicyAnnotationKeys. Nil keeps the display name the policy has.
	Annotations map[string]string `json:"annotations,omitempty"`
	// The number of places configs bind the policy at, as the caller saw it. Required to update a tier
	// or privilege that is bound; a different count fails with a conflict.
	ExpectReferences *int `json:"expectReferences,omitempty"`
}

// NewPolicyResponse copies a Policy into the API response.
func NewPolicyResponse(p *v1.Policy) PolicyResponse {
	return PolicyResponse{
		Name:            p.Name,
		ResourceVersion: p.ResourceVersion,
		Generation:      p.Generation,
		CreationTime:    p.CreationTimestamp.Time,
		WorkloadKinds:   p.Spec.WorkloadKinds,
		Rules:           p.Spec.Rules,
		Tier:            p.Spec.Tier,
		Privilege:       p.Spec.Privilege,
		Labels:          pick(p.GetLabels(), PolicyLabelKeys),
		Annotations:     pick(p.GetAnnotations(), PolicyAnnotationKeys),
	}
}

func pick(m map[string]string, keys []string) map[string]string {
	var out map[string]string
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// PolicyReference is one place a config binds a policy at.
type PolicyReference struct {
	Config     string              `json:"config"`
	TargetKind v1.PolicyTargetKind `json:"targetKind"`
	TargetName string              `json:"targetName"`
	Set        string              `json:"set"`
	// default, team or user.
	Level string `json:"level"`
	// The team id or user id; empty for default.
	Key string `json:"key,omitempty"`
}

// PolicyReferencesResponse is every place configs bind a policy at.
type PolicyReferencesResponse struct {
	Policy     string            `json:"policy"`
	Count      int               `json:"count"`
	References []PolicyReference `json:"references"`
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
	// The resource ceiling of the user's concurrent workloads and the totals of the user's teams.
	MaxResources EffectiveResources   `json:"maxResources"`
	TeamTotals   []EffectiveTeamTotal `json:"teamTotals,omitempty"`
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

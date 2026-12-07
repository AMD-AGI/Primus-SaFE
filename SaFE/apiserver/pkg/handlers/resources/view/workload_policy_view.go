/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"time"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// WorkloadPolicyResponse is one WorkloadPolicy.
type WorkloadPolicyResponse struct {
	Name            string    `json:"name"`
	ResourceVersion string    `json:"resourceVersion"`
	CreationTime    time.Time `json:"creationTime"`
	// Empty means every workload kind.
	WorkloadKinds []string       `json:"workloadKinds,omitempty"`
	Rules         v1.PolicyRules `json:"rules"`
}

// ListWorkloadPolicyResponse is every WorkloadPolicy.
type ListWorkloadPolicyResponse struct {
	Items []WorkloadPolicyResponse `json:"items"`
}

// PutWorkloadPolicyRequest writes a whole WorkloadPolicy. ResourceVersion is required to update
// one that exists and must be empty to create one.
type PutWorkloadPolicyRequest struct {
	ResourceVersion string         `json:"resourceVersion,omitempty"`
	WorkloadKinds   []string       `json:"workloadKinds,omitempty"`
	Rules           v1.PolicyRules `json:"rules"`
}

// NewWorkloadPolicyResponse copies a WorkloadPolicy into the API response.
func NewWorkloadPolicyResponse(p *v1.WorkloadPolicy) WorkloadPolicyResponse {
	return WorkloadPolicyResponse{
		Name:            p.Name,
		ResourceVersion: p.ResourceVersion,
		CreationTime:    p.CreationTimestamp.Time,
		WorkloadKinds:   p.Spec.WorkloadKinds,
		Rules:           p.Spec.Rules,
	}
}

// WorkloadPolicyConfigResponse is one WorkloadPolicyConfig.
type WorkloadPolicyConfigResponse struct {
	Name            string                  `json:"name"`
	ResourceVersion string                  `json:"resourceVersion"`
	CreationTime    time.Time               `json:"creationTime"`
	Target          v1.WorkloadPolicyTarget `json:"target"`
	AllOf           *v1.PolicyBindings      `json:"allOf,omitempty"`
	OneOf           *v1.PolicyBindings      `json:"oneOf,omitempty"`
	// The migration mark of a workspace config, e.g. a:2026-12-15T08:00:00Z.
	MigratedAt string `json:"migratedAt,omitempty"`
}

// ListWorkloadPolicyConfigResponse is every WorkloadPolicyConfig that matches the filter.
type ListWorkloadPolicyConfigResponse struct {
	Items []WorkloadPolicyConfigResponse `json:"items"`
}

// PutWorkloadPolicyConfigRequest writes a whole WorkloadPolicyConfig. ResourceVersion is required
// to update one that exists and must be empty to create one.
type PutWorkloadPolicyConfigRequest struct {
	ResourceVersion string                  `json:"resourceVersion,omitempty"`
	Target          v1.WorkloadPolicyTarget `json:"target"`
	AllOf           *v1.PolicyBindings      `json:"allOf,omitempty"`
	OneOf           *v1.PolicyBindings      `json:"oneOf,omitempty"`
}

// NewWorkloadPolicyConfigResponse copies a WorkloadPolicyConfig into the API response.
func NewWorkloadPolicyConfigResponse(c *v1.WorkloadPolicyConfig) WorkloadPolicyConfigResponse {
	return WorkloadPolicyConfigResponse{
		Name:            c.Name,
		ResourceVersion: c.ResourceVersion,
		CreationTime:    c.CreationTimestamp.Time,
		Target:          c.Spec.Target,
		AllOf:           c.Spec.AllOf,
		OneOf:           c.Spec.OneOf,
		MigratedAt:      v1.GetAnnotation(c, v1.WorkloadPolicyMigratedAtAnnotation),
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
	Workspace      string            `json:"workspace"`
	Cluster        string            `json:"cluster"`
	WorkloadKind   string            `json:"workloadKind"`
	User           string            `json:"user"`
	Teams          []string          `json:"teams"`
	Config         EffectiveConfig   `json:"config"`
	Matched        []MatchedPolicy   `json:"matched"`
	Missing        []string          `json:"missing,omitempty"`
	LowUtilization EffectiveLowUtil  `json:"lowUtilization"`
	IdleTime       EffectiveIdleTime `json:"idleTime"`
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

// EffectiveIdleTime is the sandbox idle timeout and the policy it comes from. Value is empty
// when there is none.
type EffectiveIdleTime struct {
	Value  string `json:"value"`
	Policy string `json:"policy"`
}

/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// MemberPersonal is what one member gets instead of the tier. Each value set overrides the tier
// for that dimension or scope; the rest comes from the tier.
type MemberPersonal struct {
	// The resource ceiling of the member's concurrent workloads; "-1" lifts a dimension.
	MaxResources *v1.ResourceCap `json:"maxResources,omitempty"`
	// The timeout ceiling in seconds keyed by workspace scope; -1 lifts it.
	MaxRuntime map[string]int `json:"maxRuntime,omitempty"`
	// The idle time keyed by workspace scope, e.g. "2h"; "-1" lifts it.
	IdleTime map[string]string `json:"idleTime,omitempty"`
}

// IsEmpty reports whether nothing is set.
func (p *MemberPersonal) IsEmpty() bool {
	return p == nil || (p.MaxResources == nil && len(p.MaxRuntime) == 0 && len(p.IdleTime) == 0)
}

// EffectiveResources is the resource ceiling that applies and the policy each dimension comes from.
// An empty value is no ceiling.
type EffectiveResources struct {
	CPU          string `json:"cpu,omitempty"`
	Memory       string `json:"memory,omitempty"`
	GPU          string `json:"gpu,omitempty"`
	CPUPolicy    string `json:"cpuPolicy,omitempty"`
	MemoryPolicy string `json:"memoryPolicy,omitempty"`
	GPUPolicy    string `json:"gpuPolicy,omitempty"`
	// Where the ceiling comes from: the policies, or the Qos while workload.policy_quota_enable is off.
	Source string `json:"source,omitempty"`
}

// EffectiveTeamTotal is the total ceiling of the members of one of the user's teams.
type EffectiveTeamTotal struct {
	Team   string `json:"team"`
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
	GPU    string `json:"gpu,omitempty"`
}

// MemberPolicy is what the workspace config binds for one member at oneOf.users, and the resource
// ceiling that results.
type MemberPolicy struct {
	User     string   `json:"user"`
	UserName string   `json:"userName,omitempty"`
	Teams    []string `json:"teams"`
	// The tier chosen for the member; empty when the member gets the tier of a team or the default.
	Tier string `json:"tier,omitempty"`
	// The tier the member gets without one chosen: of a team, else the default; empty for none.
	InheritedTier string          `json:"inheritedTier,omitempty"`
	Personal      *MemberPersonal `json:"personal,omitempty"`
	Privileges    []string        `json:"privileges"`
	// Other policies bound for the member, which only a system administrator changes.
	Others       []string             `json:"others,omitempty"`
	MaxResources EffectiveResources   `json:"maxResources"`
	TeamTotals   []EffectiveTeamTotal `json:"teamTotals,omitempty"`
}

// ListMemberPolicyResponse is the response of GET /workspaces/:name/member-policies.
type ListMemberPolicyResponse struct {
	Workspace string `json:"workspace"`
	// The workspace config and its resourceVersion, empty when the workspace has none yet.
	Config          string         `json:"config,omitempty"`
	ResourceVersion string         `json:"resourceVersion,omitempty"`
	Items           []MemberPolicy `json:"items"`
}

// MemberPolicyChange changes what is bound for a member. A nil field is left as it is.
type MemberPolicyChange struct {
	// The shared tier to give the member; "" gives back the tier of a team or the default.
	Tier *string `json:"tier,omitempty"`
	// Replaces the member's personal values; an empty value removes them.
	Personal *MemberPersonal `json:"personal,omitempty"`
	// Replaces the member's privileges.
	Privileges *[]string `json:"privileges,omitempty"`
}

// PutMemberPolicyRequest is the body of PUT /workspaces/:name/members/:member/policy.
type PutMemberPolicyRequest struct {
	MemberPolicyChange
	// The resourceVersion of the workspace config the change was made on; a newer one is a conflict.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// BatchMemberPolicyRequest is the body of POST /workspaces/:name/member-policies/batch.
type BatchMemberPolicyRequest struct {
	Users  []string           `json:"users"`
	Change MemberPolicyChange `json:"change"`
}

// BatchMemberPolicyResult is the outcome for one user of a batch.
type BatchMemberPolicyResult struct {
	User  string `json:"user"`
	Error string `json:"error,omitempty"`
}

// BatchMemberPolicyResponse is the response of a batch, one result per user in order.
type BatchMemberPolicyResponse struct {
	Results []BatchMemberPolicyResult `json:"results"`
}

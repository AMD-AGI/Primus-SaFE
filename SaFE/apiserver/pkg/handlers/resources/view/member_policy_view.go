/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// MemberPersonal is the special rules of one member, held by the member's personal policy at
// oneOf.users. Each value set only lets more through than the member's quota.
type MemberPersonal struct {
	// The resource ceiling of the member's concurrent workloads; "-1" lifts a dimension.
	MaxResources *v1.ResourceCap `json:"maxResources,omitempty"`
	// The timeout ceiling in seconds keyed by workspace scope; -1 lifts it.
	MaxRuntime map[string]int `json:"maxRuntime,omitempty"`
	// The sandbox idle time, e.g. "4h"; "-1" lifts it.
	IdleTime string `json:"idleTime,omitempty"`
	// Exempts the member's workloads from low utilization reclaim.
	LowUtilizationExempt bool `json:"lowUtilizationExempt,omitempty"`
}

// IsEmpty reports whether nothing is set.
func (p *MemberPersonal) IsEmpty() bool {
	return p == nil || (p.MaxResources == nil && len(p.MaxRuntime) == 0 && p.IdleTime == "" && !p.LowUtilizationExempt)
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

// MemberPolicy is what the workspace config binds for one member: the tier at allOf.users and the
// personal policy at oneOf.users, and the resource ceiling that results.
type MemberPolicy struct {
	User     string   `json:"user"`
	UserName string   `json:"userName,omitempty"`
	Teams    []string `json:"teams"`
	// The tier bound for the member; empty when the member gets the tier of a team or the default.
	Tier string `json:"tier,omitempty"`
	// The tier the member gets without one bound: of a team, else the default; empty for none.
	InheritedTier string          `json:"inheritedTier,omitempty"`
	Personal      *MemberPersonal `json:"personal,omitempty"`
	// The personal values were set by a system administrator: they are not counted against the team
	// totals and only a system administrator changes them.
	PersonalByAdmin bool `json:"personalByAdmin,omitempty"`
	// Other policies bound for the member, which only a system administrator changes.
	Others       []string             `json:"others,omitempty"`
	MaxResources EffectiveResources   `json:"maxResources"`
	TeamTotals   []EffectiveTeamTotal `json:"teamTotals,omitempty"`
}

// WorkspaceTeamPolicy is what the workspace config binds for one team at allOf.teams.
type WorkspaceTeamPolicy struct {
	Team string `json:"team"`
	// The tier of the team's members; empty when they get the default tier.
	Tier string `json:"tier,omitempty"`
	// The total ceiling of the team's members, nil for none.
	Total *v1.ResourceCap `json:"total,omitempty"`
	// Other policies bound for the team.
	Others []string `json:"others,omitempty"`
}

// ListMemberPolicyResponse is the response of GET /workspaces/:name/member-policies.
type ListMemberPolicyResponse struct {
	Workspace string `json:"workspace"`
	Cluster   string `json:"cluster"`
	// The workspace config and its resourceVersion, empty when the workspace has none yet.
	Config          string `json:"config,omitempty"`
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// The tier bound at allOf.default, empty for none.
	DefaultTier string `json:"defaultTier,omitempty"`
	// Every team the config binds something for at allOf.teams.
	Teams []WorkspaceTeamPolicy `json:"teams"`
	// Whether resource and timeout ceilings come from the policies (workload.policy_quota_enable);
	// otherwise the Qos still decides them.
	QuotaFromPolicies bool `json:"quotaFromPolicies"`
	// The migration mark of the workspace config, e.g. b:2026-12-15T08:00:00Z.
	MigratedAt string         `json:"migratedAt,omitempty"`
	Items      []MemberPolicy `json:"items"`
}

// PutWorkspaceTiersRequest is the body of PUT /workspaces/:name/tiers. A nil field is left as it is.
type PutWorkspaceTiersRequest struct {
	// The tier bound at allOf.default; "" unbinds it.
	Default *string `json:"default,omitempty"`
	// The tier of each named team at allOf.teams; "" unbinds it.
	Teams map[string]string `json:"teams,omitempty"`
	// The resourceVersion of the workspace config the change was made on; a newer one is a conflict.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// MemberPolicyChange changes what is bound for a member. A nil field is left as it is.
type MemberPolicyChange struct {
	// The tier to bind for the member at allOf.users; "" gives back the tier of a team or the default.
	Tier *string `json:"tier,omitempty"`
	// Replaces the member's personal values; an empty value removes them.
	Personal *MemberPersonal `json:"personal,omitempty"`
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// QosResponse is one default ceiling.
type QosResponse struct {
	Name         string          `json:"name"`
	MaxResources *v1.ResourceCap `json:"maxResources,omitempty"`
	MaxRuntime   map[string]int  `json:"maxRuntime,omitempty"`
	// Teams is the total resource ceiling of each team in this workspace, keyed by team id.
	Teams map[string]v1.TeamQosScope `json:"teams,omitempty"`
	// MaxRuntimeFromPolicies is set when the timeout ceilings of this workspace come from Policies:
	// MaxRuntime does not apply and can only be sent back unchanged.
	MaxRuntimeFromPolicies bool `json:"maxRuntimeFromPolicies,omitempty"`
	// ResourcesFromPolicies is set when the resource ceilings and team totals of this workspace
	// come from Policies: MaxResources and Teams do not apply and can only be sent back unchanged.
	ResourcesFromPolicies bool `json:"resourcesFromPolicies,omitempty"`
}

// ListQosResponse is every default ceiling.
type ListQosResponse struct {
	Items []QosResponse `json:"items"`
	// PolicyMaxRuntime is set when timeout ceilings are set through Policies: a new Qos or a
	// user's own Qos cannot set maxRuntime.
	PolicyMaxRuntime bool `json:"policyMaxRuntime"`
}

// PutQosRequest replaces one default ceiling. Empty fields clear that dimension.
type PutQosRequest struct {
	MaxResources *v1.ResourceCap `json:"maxResources,omitempty"`
	MaxRuntime   map[string]int  `json:"maxRuntime,omitempty"`
	// Teams replaces the total resource ceiling of each team, keyed by team id.
	Teams map[string]v1.TeamQosScope `json:"teams,omitempty"`
}

// NewQosResponse copies a Qos into the API response.
func NewQosResponse(qos *v1.Qos) QosResponse {
	if qos == nil {
		return QosResponse{}
	}
	return QosResponse{
		Name:         qos.Name,
		MaxResources: qos.Spec.MaxResources,
		MaxRuntime:   qos.Spec.MaxRuntime,
		Teams:        qos.Spec.Teams,
	}
}

// NormalizeQosTeams normalizes and validates the total resource ceiling of each team.
// An entry with no ceiling is dropped, and an empty result is nil so an update clears the teams.
func NormalizeQosTeams(teams map[string]v1.TeamQosScope) (map[string]v1.TeamQosScope, error) {
	result := make(map[string]v1.TeamQosScope, len(teams))
	for team, scope := range teams {
		if msgs := validation.IsDNS1123Label(team); len(msgs) > 0 {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid team id %q: %s", team, strings.Join(msgs, "; ")))
		}
		scope.MaxResources = NormalizeQosResources(scope.MaxResources)
		if err := ValidateQosLimits(scope.MaxResources, nil); err != nil {
			return nil, err
		}
		if scope.MaxResources == nil {
			continue
		}
		result[team] = scope
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

// NormalizeQosResources trims resource fields and stores a bare memory number as Gi.
// An empty cap is returned as nil so an update clears the resource ceiling.
func NormalizeQosResources(cap *v1.ResourceCap) *v1.ResourceCap {
	if cap == nil {
		return nil
	}
	normalized := &v1.ResourceCap{
		CPU:    strings.TrimSpace(cap.CPU),
		Memory: memoryAsGi(strings.TrimSpace(cap.Memory)),
		GPU:    strings.TrimSpace(cap.GPU),
	}
	if normalized.CPU == "" && normalized.Memory == "" && normalized.GPU == "" {
		return nil
	}
	return normalized
}

// memoryAsGi appends Gi when memory has no unit. A value that already has a unit is unchanged.
func memoryAsGi(value string) string {
	if value == "" {
		return ""
	}
	for _, r := range value {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			return value
		}
	}
	return value + "Gi"
}

// ValidateQosLimits rejects a resource quantity or a non-positive timeout that cannot be enforced.
func ValidateQosLimits(cap *v1.ResourceCap, runtime map[string]int) error {
	if cap != nil {
		for _, item := range []struct{ name, value string }{
			{"cpu", cap.CPU}, {"memory", cap.Memory}, {"gpu", cap.GPU},
		} {
			if strings.TrimSpace(item.value) == "" {
				continue
			}
			quantity, err := resource.ParseQuantity(item.value)
			if err != nil || quantity.Sign() <= 0 {
				return commonerrors.NewBadRequest(fmt.Sprintf("invalid %s limit %q", item.name, item.value))
			}
		}
	}
	for scope, seconds := range runtime {
		if !knownQosScope(scope) || seconds <= 0 {
			return commonerrors.NewBadRequest(fmt.Sprintf("invalid timeout for scope %q", scope))
		}
	}
	return nil
}

// knownQosScope reports whether name is a workspace scope that can carry a timeout.
func knownQosScope(name string) bool {
	switch v1.WorkspaceScope(name) {
	case v1.TrainScope, v1.InferScope, v1.AuthoringScope, v1.CICDScope, v1.RayScope, v1.SandboxScope:
		return true
	default:
		return false
	}
}

// ValidateUserQos checks each per-workspace ceiling. Top-level fields are rejected.
func ValidateUserQos(qos *v1.UserQos) error {
	if qos == nil {
		return nil
	}
	if qos.MaxResources != nil || len(qos.MaxRuntime) > 0 {
		return commonerrors.NewBadRequest("a user qos is set per workspace in workspaces")
	}
	for workspaceID, scope := range qos.Workspaces {
		if strings.TrimSpace(workspaceID) == "" {
			return commonerrors.NewBadRequest("qos workspace id is required")
		}
		if err := ValidateQosLimits(scope.MaxResources, scope.MaxRuntime); err != nil {
			return err
		}
	}
	return nil
}

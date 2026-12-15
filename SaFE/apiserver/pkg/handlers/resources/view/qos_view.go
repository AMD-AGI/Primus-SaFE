/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"strings"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// QosResponse is one default ceiling.
type QosResponse struct {
	Name         string          `json:"name"`
	MaxResources *v1.ResourceCap `json:"maxResources,omitempty"`
	MaxRuntime   map[string]int  `json:"maxRuntime,omitempty"`
	// Teams is the total resource ceiling of each team in this workspace, keyed by team id.
	Teams map[string]v1.TeamQosScope `json:"teams,omitempty"`
	// MaxRuntimeFromPolicies is always set: the Qos no longer applies.
	MaxRuntimeFromPolicies bool `json:"maxRuntimeFromPolicies,omitempty"`
}

// ListQosResponse is every default ceiling.
type ListQosResponse struct {
	Items []QosResponse `json:"items"`
	// PolicyMaxRuntime is always set: timeout ceilings are set through Policies.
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

		MaxRuntimeFromPolicies: true,
	}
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

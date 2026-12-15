/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"strings"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// NormalizeResources trims resource fields and stores a bare memory number as Gi.
// An empty cap is returned as nil so an update clears the resource ceiling.
func NormalizeResources(cap *v1.ResourceCap) *v1.ResourceCap {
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

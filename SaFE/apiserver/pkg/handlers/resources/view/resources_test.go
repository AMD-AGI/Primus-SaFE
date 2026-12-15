/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestNormalizeResources(t *testing.T) {
	normalized := NormalizeResources(&v1.ResourceCap{CPU: " 4 ", Memory: "512", GPU: " 1 "})
	if normalized == nil || normalized.CPU != "4" || normalized.Memory != "512Gi" || normalized.GPU != "1" {
		t.Fatalf("normalized: %+v", normalized)
	}
	if NormalizeResources(nil) != nil {
		t.Fatal("nil stays nil")
	}
	if NormalizeResources(&v1.ResourceCap{}) != nil {
		t.Fatal("an empty cap is cleared")
	}
	kept := NormalizeResources(&v1.ResourceCap{Memory: "512Gi"})
	if kept == nil || kept.Memory != "512Gi" {
		t.Fatalf("a unit is kept: %+v", kept)
	}
}

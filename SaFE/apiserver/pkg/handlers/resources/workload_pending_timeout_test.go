/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"testing"

	"gotest.tools/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
)

// TestApplyWorkloadPatchPendingTimeout covers the pending timeout change of a pending and a running workload.
func TestApplyWorkloadPatchPendingTimeout(t *testing.T) {
	value := 120
	negative := -1

	pending := &v1.Workload{}
	assert.NilError(t, applyWorkloadPatch(pending, &view.PatchWorkloadRequest{PendingTimeout: &value}))
	assert.Equal(t, pending.GetPendingTimeout(), 120)

	assert.Assert(t, applyWorkloadPatch(pending, &view.PatchWorkloadRequest{PendingTimeout: &negative}) != nil)

	running := &v1.Workload{}
	running.Status.Phase = v1.WorkloadRunning
	assert.Assert(t, applyWorkloadPatch(running, &view.PatchWorkloadRequest{PendingTimeout: &value}) != nil)
	assert.Equal(t, running.GetPendingTimeout(), 0)

	unchanged := 0
	assert.NilError(t, applyWorkloadPatch(running, &view.PatchWorkloadRequest{PendingTimeout: &unchanged}))
}

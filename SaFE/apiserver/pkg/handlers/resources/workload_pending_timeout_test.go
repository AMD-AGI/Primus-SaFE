/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"testing"
	"time"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
)

// TestApplyWorkloadPatchPendingTimeout covers the pending timeout change of a workload that waits to start
// and of a running one.
func TestApplyWorkloadPatchPendingTimeout(t *testing.T) {
	value := 120
	negative := -1

	pending := &v1.Workload{}
	assert.NilError(t, applyWorkloadPatch(pending, &view.PatchWorkloadRequest{PendingTimeout: &value}))
	assert.Equal(t, pending.GetPendingTimeout(), 120)

	assert.Assert(t, applyWorkloadPatch(pending, &view.PatchWorkloadRequest{PendingTimeout: &negative}) != nil)

	notReady := &v1.Workload{}
	notReady.Status.Phase = v1.WorkloadNotReady
	assert.NilError(t, applyWorkloadPatch(notReady, &view.PatchWorkloadRequest{PendingTimeout: &value}))
	assert.Equal(t, notReady.GetPendingTimeout(), 120)

	started := &v1.Workload{}
	started.Status.Phase = v1.WorkloadNotReady
	started.Status.StartTime = &metav1.Time{Time: time.Now()}
	assert.Assert(t, applyWorkloadPatch(started, &view.PatchWorkloadRequest{PendingTimeout: &value}) != nil)

	running := &v1.Workload{}
	running.Status.Phase = v1.WorkloadRunning
	assert.Assert(t, applyWorkloadPatch(running, &view.PatchWorkloadRequest{PendingTimeout: &value}) != nil)
	assert.Equal(t, running.GetPendingTimeout(), 0)

	unchanged := 0
	assert.NilError(t, applyWorkloadPatch(running, &view.PatchWorkloadRequest{PendingTimeout: &unchanged}))
}

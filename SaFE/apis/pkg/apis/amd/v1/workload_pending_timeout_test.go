/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestIsPendingTimeout covers the states a pending timeout does and does not apply to.
func TestIsPendingTimeout(t *testing.T) {
	seconds := 60
	created := metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	newWorkload := func() *Workload {
		w := &Workload{}
		w.CreationTimestamp = created
		w.Spec.PendingTimeout = &seconds
		return w
	}

	assert.True(t, newWorkload().IsPendingTimeout(time.Time{}))

	disabled := newWorkload()
	disabled.Spec.PendingTimeout = nil
	assert.False(t, disabled.IsPendingTimeout(time.Time{}))

	fresh := newWorkload()
	fresh.CreationTimestamp = metav1.Now()
	assert.False(t, fresh.IsPendingTimeout(time.Time{}))

	started := newWorkload()
	started.Status.StartTime = &metav1.Time{Time: time.Now()}
	assert.False(t, started.IsPendingTimeout(time.Time{}))

	scheduled := newWorkload()
	assert.False(t, scheduled.IsPendingTimeout(time.Now().Add(time.Hour)))
	assert.True(t, scheduled.IsPendingTimeout(time.Now().Add(-time.Hour)))

	running := newWorkload()
	running.Status.Phase = WorkloadRunning
	assert.False(t, running.IsPendingTimeout(time.Time{}))

	notReady := newWorkload()
	notReady.Status.Phase = WorkloadNotReady
	assert.True(t, notReady.IsPendingTimeout(time.Time{}))

	updating := newWorkload()
	updating.Status.Phase = WorkloadUpdating
	assert.False(t, updating.IsPendingTimeout(time.Time{}))

	restarting := newWorkload()
	restarting.Status.Phase = WorkloadNotReady
	restarting.Status.StartTime = &metav1.Time{Time: time.Now()}
	assert.False(t, restarting.IsPendingTimeout(time.Time{}))

	ended := newWorkload()
	ended.Status.Phase = WorkloadFailed
	assert.False(t, ended.IsPendingTimeout(time.Time{}))
}

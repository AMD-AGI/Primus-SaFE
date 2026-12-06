/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestMutateStatusOffload(t *testing.T) {
	plain := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}
	mutateStatusOffload(plain)
	assert.Equal(t, v1.IsWorkloadStatusOffloadEnabled(plain), true)

	sandbox := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "sbx-1",
		Labels: map[string]string{sandboxIDLabel: "sbx-1"},
	}}
	mutateStatusOffload(sandbox)
	assert.Equal(t, v1.IsWorkloadStatusOffloadEnabled(sandbox), false)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func TestSetSandboxIdleTimeout(t *testing.T) {
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{
		IdleTime: map[v1.WorkspaceScope]string{v1.SandboxScope: "2h", v1.TrainScope: "3h"},
	}}
	off := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "off"},
		Spec: v1.WorkloadPolicySpec{WorkloadKinds: []string{common.SandboxKind}, Rules: v1.PolicyRules{IdleTime: v1.NoLimitStr}}}
	cfg := &v1.WorkloadPolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-off"},
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetWorkspace, Name: "off"},
			AllOf: &v1.PolicyBindings{Default: []string{"off"}}}}
	r := &DispatcherReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "off"}}, off, cfg).Build()}
	workload := func(workspace, kind string) *v1.Workload {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
		w.Spec.Workspace = workspace
		w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: common.DefaultVersion, Kind: kind}
		return w
	}
	ctx := context.Background()

	w := workload("ws", common.SandboxKind)
	assert.NilError(t, r.setSandboxIdleTimeout(ctx, w))
	assert.Equal(t, v1.GetAnnotation(w, sandboxIdleTimeoutAnnotation), "2h")

	// The PyTorchJob of an Agent Sandbox grant takes the Train idle time, as before the policies.
	w = workload("ws", common.PytorchJobKind)
	assert.NilError(t, r.setSandboxIdleTimeout(ctx, w))
	assert.Equal(t, v1.GetAnnotation(w, sandboxIdleTimeoutAnnotation), "3h")

	// A policy without a timeout removes the one an earlier dispatch wrote.
	w = workload("off", common.SandboxKind)
	v1.SetAnnotation(w, sandboxIdleTimeoutAnnotation, "2h")
	assert.NilError(t, r.setSandboxIdleTimeout(ctx, w))
	_, ok := w.GetAnnotations()[sandboxIdleTimeoutAnnotation]
	assert.Assert(t, !ok)

	// Without any policy a value set on the workload is kept.
	w = workload("none", common.SandboxKind)
	v1.SetAnnotation(w, sandboxIdleTimeoutAnnotation, "1h")
	assert.NilError(t, r.setSandboxIdleTimeout(ctx, w))
	assert.Equal(t, v1.GetAnnotation(w, sandboxIdleTimeoutAnnotation), "1h")
}

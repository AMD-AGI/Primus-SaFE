/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

func TestWorkspacePolicyWriteBack(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{
		IdleTime: map[v1.WorkspaceScope]string{v1.SandboxScope: "2h", v1.TrainScope: "1h"},
	}}
	idle := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "idle"},
		Spec: v1.WorkloadPolicySpec{WorkloadKinds: []string{common.SandboxKind}, Rules: v1.PolicyRules{IdleTime: "6h"}}}
	cfg := &v1.WorkloadPolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws"},
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetWorkspace, Name: "ws"},
			AllOf: &v1.PolicyBindings{Default: []string{"idle"}}}}
	other := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: v1.WorkspaceSpec{
		IdleTime: map[v1.WorkspaceScope]string{v1.SandboxScope: "2h"},
	}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, idle, cfg, other).Build()
	r := &WorkspacePolicyWriteBack{Client: c}
	ctx := context.Background()

	for _, name := range []string{"ws", "other", "gone"} {
		_, err := r.Reconcile(ctx, ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: name}})
		require.NoError(t, err)
	}
	got := &v1.Workspace{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "ws"}, got))
	assert.Equal(t, map[v1.WorkspaceScope]string{v1.SandboxScope: "6h"}, got.Spec.IdleTime)
	assert.Nil(t, got.Spec.LowUtilization)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "other"}, got))
	assert.Equal(t, "2h", got.Spec.IdleTime[v1.SandboxScope], "a workspace without a config is left alone")

	assert.Equal(t, []ctrlruntime.Request{{NamespacedName: client.ObjectKey{Name: "ws"}}}, r.policyWorkspaces(ctx, idle))
	assert.Empty(t, configWorkspace(ctx, &v1.WorkloadPolicyConfig{
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetCluster, Name: "c1"}}}))
}

func TestWorkspacePolicyWriteBackFailureIsCounted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{
		IdleTime: map[v1.WorkspaceScope]string{v1.SandboxScope: "2h"},
	}}
	idle := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "idle"},
		Spec: v1.WorkloadPolicySpec{WorkloadKinds: []string{common.SandboxKind}, Rules: v1.PolicyRules{IdleTime: "6h"}}}
	cfg := &v1.WorkloadPolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws"},
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetWorkspace, Name: "ws"},
			AllOf: &v1.PolicyBindings{Default: []string{"idle"}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws, idle, cfg).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return errors.New("boom")
			},
		}).Build()
	r := &WorkspacePolicyWriteBack{Client: c}

	before := testutil.ToFloat64(metrics.WorkspacePolicyWriteBackFailuresTotal)
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: "ws"}})
	assert.Error(t, err)
	assert.Equal(t, before+1, testutil.ToFloat64(metrics.WorkspacePolicyWriteBackFailuresTotal))
}

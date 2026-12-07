/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

func runClient(t *testing.T, objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestPlanApplyCompare(t *testing.T) {
	a := legacyWorkspace()
	a.Name, a.UID = "a", "uid-a"
	b := legacyWorkspace()
	b.Name, b.UID = "b", "uid-b"
	plain := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	c := runClient(t, a, b, plain)
	ctx := context.Background()

	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	plan, err := NewPlan(ctx, c, Options{Now: func() time.Time { return now }})
	require.NoError(t, err)
	// Two workspaces with the same content share four policies.
	assert.Len(t, plan.Policies, 4)
	assert.Len(t, plan.Create, 2)
	assert.Equal(t, "a:2026-12-15T08:00:00Z", v1.GetAnnotation(plan.Create[0], v1.WorkloadPolicyMigratedAtAnnotation))
	assert.Equal(t, "skip", plan.Results[2].Action)

	assert.Zero(t, plan.Apply(ctx, c))
	out := &bytes.Buffer{}
	plan.Write(out)
	assert.Contains(t, out.String(), "workspaces: 2 create, 0 attach, 1 skip; 4 new policies")

	diffs, err := Compare(ctx, c)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	// A rerun does nothing.
	plan, err = NewPlan(ctx, c, Options{})
	require.NoError(t, err)
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
	assert.Empty(t, plan.Update)
}

func TestPlanAttachClusterDefault(t *testing.T) {
	a := legacyWorkspace()
	a.Name = "a"
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	lt := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "lt"}, Spec: v1.WorkloadPolicySpec{
		WorkloadKinds: []string{common.RayJobKind},
		Rules: v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Mode: v1.LowUtilizationAverage,
			Rules: []v1.LowUtilizationRule{{Threshold: 10, Window: "1h"}}}}}}
	cluster := &v1.WorkloadPolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"lt"}}}}
	byHand := &v1.WorkloadPolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-b"},
		Spec: v1.WorkloadPolicyConfigSpec{Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetWorkspace, Name: "b"},
			AllOf: &v1.PolicyBindings{Default: []string{"mine"}}}}
	c := runClient(t, a, b, lt, cluster, byHand)
	ctx := context.Background()

	// The first run migrates a without the cluster default.
	plan, err := NewPlan(ctx, c, Options{})
	require.NoError(t, err)
	require.Zero(t, plan.Apply(ctx, c))
	diffs, err := Compare(ctx, c)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	// A rerun with the flag attaches it to a, whose config the migration made, and not to b.
	plan, err = NewPlan(ctx, c, Options{AttachClusterDefault: true})
	require.NoError(t, err)
	require.Len(t, plan.Update, 1)
	assert.Equal(t, "workspace-a", plan.Update[0].Name)
	require.Zero(t, plan.Apply(ctx, c))
	diffs, err = Compare(ctx, c)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	assert.Equal(t, Difference{Workspace: "a", Kind: common.RayJobKind, Rule: policy.RuleLowUtilization,
		Legacy: "none", Policies: `allOf[{"rules":[{"threshold":10,"window":"1h"}],"mode":"Average"}]`}, diffs[0])
}

func TestWriteBack(t *testing.T) {
	ws := legacyWorkspace()
	policies, _ := PhaseA(ws)
	names := []string{}
	for _, p := range policies {
		names = append(names, p.Name)
	}
	cfg := NewWorkspaceConfig(ws, names)
	changed, conflicts := WriteBack(ws, effective(ws, cfg, policies))
	assert.True(t, changed, "the legacy single rule becomes rules and the Infer idle time is dropped")
	assert.Empty(t, conflicts)
	assert.Equal(t, map[v1.WorkspaceScope]string{v1.SandboxScope: "2h", v1.TrainScope: "1h"}, ws.Spec.IdleTime)
	assert.Equal(t, []v1.LowUtilizationRule{{Threshold: 5, Window: "1h"}}, ws.Spec.LowUtilization[v1.TrainScope].Rules)
	changed, _ = WriteBack(ws, effective(ws, cfg, policies))
	assert.False(t, changed)

	cfg.Spec.AllOf = nil
	changed, _ = WriteBack(ws, effective(ws, cfg, policies))
	assert.True(t, changed)
	assert.Nil(t, ws.Spec.LowUtilization)
	assert.Nil(t, ws.Spec.IdleTime)
}

func TestCompareIndexesWorkspacesListedOutOfOrder(t *testing.T) {
	z := legacyWorkspace()
	z.Name = "z"
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	c := fake.NewClientBuilder().WithScheme(func() *runtime.Scheme {
		scheme := runtime.NewScheme()
		require.NoError(t, v1.AddToScheme(scheme))
		return scheme
	}()).WithObjects(z, a).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := cl.List(ctx, list, opts...); err != nil {
				return err
			}
			if ws, ok := list.(*v1.WorkspaceList); ok {
				slices.Reverse(ws.Items)
			}
			return nil
		},
	}).Build()
	diffs, err := Compare(context.Background(), c)
	require.NoError(t, err)
	assert.Empty(t, diffs, "each workspace is compared with its own legacy fields")
}

func TestApplyCountsWorkspacesThePlanCouldNotMigrate(t *testing.T) {
	ws := legacyWorkspace()
	made, _ := PhaseA(ws)
	clash := made[0].DeepCopy()
	clash.Spec.Rules.LowUtilization.Rules[0].Threshold = 50
	c := runClient(t, ws, clash)
	plan, err := NewPlan(context.Background(), c, Options{})
	require.NoError(t, err)
	assert.Equal(t, 1, plan.Apply(context.Background(), c))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"bytes"
	"context"
	"slices"
	"strings"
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
	assert.Equal(t, "a:2026-12-15T08:00:00Z", v1.GetAnnotation(plan.Create[0], v1.PolicyMigratedAtAnnotation))
	assert.Equal(t, "skip", plan.Results[2].Action)

	assert.Zero(t, plan.Apply(ctx, c))
	out := &bytes.Buffer{}
	plan.Write(out)
	assert.Contains(t, out.String(), "workspaces: 2 create, 0 attach, 1 skip; 4 new policies")

	diffs, err := Compare(ctx, c, false)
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
	lt := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "lt"}, Spec: v1.PolicySpec{
		WorkloadKinds: []string{common.RayJobKind},
		Rules: v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Mode: v1.LowUtilizationAverage,
			Rules: []v1.LowUtilizationRule{{Threshold: 10, Window: "1h"}}}}}}
	cluster := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"lt"}}}}
	byHand := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-b"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "b"},
			AllOf: &v1.PolicyBindings{Default: []string{"mine"}}}}
	c := runClient(t, a, b, lt, cluster, byHand)
	ctx := context.Background()

	// The first run migrates a without the cluster default.
	plan, err := NewPlan(ctx, c, Options{})
	require.NoError(t, err)
	require.Zero(t, plan.Apply(ctx, c))
	diffs, err := Compare(ctx, c, false)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	// A rerun with the flag attaches it to a, whose config the migration made, and not to b.
	plan, err = NewPlan(ctx, c, Options{AttachClusterDefault: true})
	require.NoError(t, err)
	require.Len(t, plan.Update, 1)
	assert.Equal(t, "workspace-a", plan.Update[0].Name)
	require.Zero(t, plan.Apply(ctx, c))
	diffs, err = Compare(ctx, c, false)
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
	diffs, err := Compare(context.Background(), c, false)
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

func TestPlanMovesQosMaxRuntime(t *testing.T) {
	everyScope := map[string]int{}
	for _, scope := range scopes {
		everyScope[string(scope)] = 43200
	}
	a := legacyWorkspace()
	a.Name, a.UID = "a", "uid-a"
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	d := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "d"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	plain := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qosA := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.QosSpec{MaxRuntime: everyScope}}
	qosB := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "b"},
		Spec: v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 43200}}}
	byHand := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-d"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "d"},
			AllOf: &v1.PolicyBindings{Default: []string{"mine"}}}}
	u1 := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}, Spec: v1.UserSpec{Qos: &v1.UserQos{
		Workspaces: map[string]v1.UserQosScope{"a": {MaxRuntime: map[string]int{string(v1.TrainScope): 7200}}}}}}
	c := runClient(t, a, b, d, plain, qosA, qosB, byHand, u1)
	ctx := context.Background()

	// Phase a first, as released on 12-15.
	plan, err := NewPlan(ctx, c, Options{})
	require.NoError(t, err)
	require.Zero(t, plan.Apply(ctx, c))
	// The policies alone decide, so every Qos timeout ceiling not moved yet is a difference.
	diffs, err := Compare(ctx, c, true)
	require.NoError(t, err)
	require.NotEmpty(t, diffs)
	for _, diff := range diffs {
		assert.Equal(t, policy.RuleMaxRuntime, diff.Rule)
		assert.Equal(t, "none", diff.Policies)
	}

	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	// Without --drop-personal-runtime, a workspace where a user has an own ceiling keeps its Qos.
	plan, err = NewPlan(ctx, c, Options{MaxRuntime: true, Now: func() time.Time { return now }})
	require.NoError(t, err)
	actions := map[string]*Result{}
	for _, r := range plan.Results {
		actions[r.Workspace] = r
	}
	assert.Equal(t, "skip", actions["a"].Action)
	assert.Contains(t, strings.Join(actions["a"].Notes, "; "),
		"maxRuntime kept in the Qos: user u1 maxRuntime[Train]=7200; personal timeout ceilings are no longer supported")
	assert.Equal(t, "create", actions["b"].Action)
	assert.Len(t, actions["b"].Policies, 1)
	assert.Equal(t, "attach", actions["d"].Action, "a config made by hand is marked too")
	assert.Equal(t, "skip", actions["plain"].Action)
	require.Len(t, plan.Policies, 1)
	require.Zero(t, plan.Apply(ctx, c))
	// Only the workspace whose ceilings stayed in the Qos still differs.
	diffs, err = Compare(ctx, c, true)
	require.NoError(t, err)
	require.NotEmpty(t, diffs)
	for _, diff := range diffs {
		assert.True(t, diff.Workspace == "a" || diff.Workspace == "a user u1", diff.Workspace)
	}

	plan, err = NewPlan(ctx, c, Options{MaxRuntime: true, DropPersonalRuntime: true, Now: func() time.Time { return now }})
	require.NoError(t, err)
	// The ceilings of every scope are one policy, named by content.
	require.Len(t, plan.Policies, 1)
	assert.Equal(t, everyScope, plan.Policies[0].Spec.Rules.MaxRuntime)
	require.Len(t, plan.Results, 4)
	assert.Equal(t, "attach", plan.Results[0].Action)
	assert.Contains(t, plan.Results[0].Notes, "dropped personal timeout ceilings: user u1 maxRuntime[Train]=7200")
	require.Zero(t, plan.Apply(ctx, c))

	for _, name := range []string{"workspace-a", "workspace-b", "workspace-d"} {
		cfg := &v1.PolicyConfig{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: name}, cfg))
		assert.Equal(t, "2026-12-28T08:00:00Z", v1.GetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation), name)
	}
	cfg := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-d"}, cfg))
	assert.Equal(t, []string{"mine"}, cfg.Spec.AllOf.Default)

	// Only the dropped personal ceiling decides differently.
	diffs, err = Compare(ctx, c, true)
	require.NoError(t, err)
	require.Len(t, diffs, len(policy.KindsOfScope(v1.TrainScope)))
	for _, diff := range diffs {
		assert.Equal(t, "a user u1", diff.Workspace)
		assert.Equal(t, policy.RuleMaxRuntime, diff.Rule)
		assert.Equal(t, "7200s", diff.Legacy)
		assert.Equal(t, "43200s", diff.Policies)
	}

	// A rerun does nothing.
	plan, err = NewPlan(ctx, c, Options{MaxRuntime: true, DropPersonalRuntime: true})
	require.NoError(t, err)
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
	assert.Empty(t, plan.Update)
}

// TestPlanRuntimeOnlyConfig verifies the config a workspace gets only for its timeout ceilings:
// it keeps the bindings of the cluster config it fell back to, and out of range values are moved
// into the range of a policy.
func TestPlanRuntimeOnlyConfig(t *testing.T) {
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	e := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "e", UID: "uid-e"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qosB := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: v1.QosSpec{MaxRuntime: map[string]int{
		string(v1.TrainScope): 30, string(v1.InferScope): 45 * 24 * 3600,
	}}}
	cluster := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"cl-lowutil"}},
			OneOf: &v1.PolicyBindings{Default: []string{"cl-exempt"}}}}
	u1 := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}, Spec: v1.UserSpec{Qos: &v1.UserQos{
		Workspaces: map[string]v1.UserQosScope{"e": {MaxRuntime: map[string]int{string(v1.TrainScope): 7200}}}}}}
	c := runClient(t, b, e, qosB, cluster, u1)
	ctx := context.Background()

	plan, err := NewPlan(ctx, c, Options{MaxRuntime: true, DropPersonalRuntime: true})
	require.NoError(t, err)
	require.Len(t, plan.Results, 2)
	notes := strings.Join(plan.Results[0].Notes, "; ")
	assert.Contains(t, notes, "maxRuntime[Train]=30: below 60, raised to it")
	assert.Contains(t, notes, "maxRuntime[Infer]=3888000: above 2592000, no ceiling")
	assert.Contains(t, notes, "keeps a copy of the bindings of cluster-c1; later changes to it no longer reach this workspace")
	require.Len(t, plan.Policies, 1)
	assert.Empty(t, plan.Policies[0].Spec.WorkloadKinds)
	assert.Equal(t, map[string]int{string(v1.TrainScope): 60, string(v1.InferScope): v1.NoLimit},
		plan.Policies[0].Spec.Rules.MaxRuntime)
	require.Zero(t, plan.Apply(ctx, c))

	for _, name := range []string{"workspace-b", "workspace-e"} {
		cfg := &v1.PolicyConfig{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: name}, cfg))
		assert.Contains(t, cfg.Spec.AllOf.Default, "cl-lowutil", name)
		assert.Equal(t, []string{"cl-exempt"}, cfg.Spec.OneOf.Default, name)
		assert.NotEmpty(t, v1.GetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation), name)
	}
}

// TestPlanKeepsQosMaxRuntimeNextToPolicyCeilings verifies that the timeout ceilings stay in the
// Qos where moving them would combine them with policies that already set maxRuntime.
func TestPlanKeepsQosMaxRuntimeNextToPolicyCeilings(t *testing.T) {
	train := map[string]int{string(v1.TrainScope): 7200}
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	d := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "d", UID: "uid-d"}, Spec: v1.WorkspaceSpec{Cluster: "c2"}}
	ptHour := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "pt-1h"}, Spec: v1.PolicySpec{
		WorkloadKinds: []string{common.PytorchJobKind}, Rules: v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): 3600}}}}
	cluster := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"pt-1h"}}}}
	own := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-d"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "d"},
			OneOf: &v1.PolicyBindings{Default: []string{"pt-1h"}}}}
	c := runClient(t, b, d, ptHour, cluster, own,
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: v1.QosSpec{MaxRuntime: train}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "d"}, Spec: v1.QosSpec{MaxRuntime: train}})
	ctx := context.Background()

	plan, err := NewPlan(ctx, c, Options{MaxRuntime: true})
	require.NoError(t, err)
	require.Len(t, plan.Results, 2)
	for i, config := range []string{"cluster-c1", "workspace-d"} {
		assert.Equal(t, "skip", plan.Results[i].Action)
		assert.Contains(t, plan.Results[i].Notes, "maxRuntime kept in the Qos: "+config+
			" binds pt-1h, which set maxRuntime and would change the timeout ceilings; move them by hand")
	}
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
	assert.Empty(t, plan.Update)
	// The ceilings kept in the Qos no longer apply, so the comparison shows them.
	diffs, err := Compare(ctx, c, true)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, diff := range diffs {
		if diff.Rule == policy.RuleMaxRuntime && diff.Kind == common.PytorchJobKind {
			seen[diff.Workspace] = true
			assert.Equal(t, "7200s", diff.Legacy)
		}
	}
	assert.Equal(t, map[string]bool{"b": true, "d": true}, seen)
}

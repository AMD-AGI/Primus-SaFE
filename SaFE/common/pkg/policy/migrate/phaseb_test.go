/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

func ownCap(name, workspace string, c v1.ResourceCap) *v1.User {
	return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Qos: &v1.UserQos{
		Workspaces: map[string]v1.UserQosScope{workspace: {MaxResources: &c}}}}}
}

func TestPhaseB(t *testing.T) {
	q := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{CPU: "128", Memory: "0", GPU: "32"},
		Teams: map[string]v1.TeamQosScope{
			"t1": {MaxResources: &v1.ResourceCap{GPU: "64"}},
			"t2": {MaxResources: &v1.ResourceCap{GPU: "0"}},
		}}}
	users := []v1.User{*ownCap("u1", "ws", v1.ResourceCap{CPU: "64"}), *ownCap("u2", "other", v1.ResourceCap{GPU: "8"})}

	bindings, notes, err := PhaseB(q, users, "ws")
	require.NoError(t, err)
	require.Len(t, bindings, 4)
	assert.Equal(t, Binding{Set: policy.SetAllOf, Level: policy.LevelDefault,
		Policy: NewPolicy(policy.RuleMaxResources, nil, v1.PolicyRules{MaxResources: &v1.ResourceCap{CPU: "128", GPU: "32"}})},
		bindings[0])
	assert.Equal(t, Binding{Set: policy.SetAllOf, Level: policy.LevelTeam, Key: "t1",
		Policy: NewPolicy(policy.RuleTeamMaxResources, nil, v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "64"}})},
		bindings[1])
	// The own ceiling takes the dimensions it leaves unset from the Qos, and holds the user both ways.
	own := NewPolicy(policy.RuleMaxResources, nil, v1.PolicyRules{MaxResources: &v1.ResourceCap{CPU: "64", GPU: "32"}})
	assert.Equal(t, Binding{Set: policy.SetOneOf, Level: policy.LevelUser, Key: "u1", Policy: own}, bindings[2])
	assert.Equal(t, Binding{Set: policy.SetAllOf, Level: policy.LevelUser, Key: "u1", Policy: own}, bindings[3])
	assert.Equal(t, []string{"user u1: team totals on gpu no longer apply to the user, who has an own ceiling"}, notes)

	_, _, err = PhaseB(&v1.Qos{Spec: v1.QosSpec{Teams: map[string]v1.TeamQosScope{
		"t1": {MaxResources: &v1.ResourceCap{GPU: "-1"}}}}}, nil, "ws")
	assert.ErrorContains(t, err, "teams[t1].gpu: -1 is not allowed here")
	_, _, err = PhaseB(nil, []v1.User{*ownCap("u1", "ws", v1.ResourceCap{GPU: "1.5"})}, "ws")
	assert.ErrorContains(t, err, "user u1 maxResources.gpu: must be a whole number")

	assert.False(t, HasPhaseB(&v1.Qos{Spec: v1.QosSpec{MaxRuntime: map[string]int{"Train": 60}}}, users, "ws2"))
	assert.True(t, HasPhaseB(nil, users, "other"))
}

// An own ceiling below the workspace's still holds the user once it is bound both ways.
func TestPhaseBStricterOwnCeiling(t *testing.T) {
	q := &v1.Qos{Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "112"}}}
	user := ownCap("u1", "ws", v1.ResourceCap{GPU: "32"})
	bindings, _, err := PhaseB(q, []v1.User{*user}, "ws")
	require.NoError(t, err)
	cfg := NewWorkspaceConfig(&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}}, nil)
	policies := map[string]*v1.Policy{}
	for _, b := range bindings {
		Bind(cfg, b)
		policies[b.Policy.Name] = b.Policy
	}
	e := &policy.Effective{Config: cfg, Source: policy.SourceWorkspace, Policies: policies}
	got := e.Quota("u1", nil)
	assert.Equal(t, describeQuota(qos.Quota{Users: []qos.Limits{{GPU: "32"}}}), describeQuota(got))
}

func TestPlanMovesQuota(t *testing.T) {
	a := legacyWorkspace()
	a.Name, a.UID = "a", "uid-a"
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	byHand := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "c"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	plain := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qosOf := func(name, gpu string) *v1.Qos {
		return &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: gpu}}}
	}
	qosA := qosOf("a", "32")
	qosA.Spec.Teams = map[string]v1.TeamQosScope{"t1": {MaxResources: &v1.ResourceCap{GPU: "64"}}}
	cluster := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"lt"}, Teams: map[string][]string{"t9": {"lt"}}},
			OneOf: &v1.PolicyBindings{Default: []string{"loose"}}}}
	mine := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "mine"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}}}}
	configC := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-c"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "c"},
			AllOf: &v1.PolicyBindings{Default: []string{"mine"}}}}
	c := runClient(t, a, b, byHand, plain, qosA, qosOf("b", "16"), qosOf("c", "16"), qosOf("gone", "16"),
		cluster, mine, configC,
		ownCap("u1", "a", v1.ResourceCap{GPU: "112"}), ownCap("u2", "a", v1.ResourceCap{GPU: "8"}),
		ownCap("u3", "b", v1.ResourceCap{GPU: "4"}))
	ctx := context.Background()

	plan, err := NewPlan(ctx, c, Options{})
	require.NoError(t, err)
	require.Zero(t, plan.Apply(ctx, c))
	diffs, err := Compare(ctx, c, false, true)
	require.NoError(t, err)
	assert.Empty(t, diffs, "the Qos keeps applying until the configs are marked")

	now := time.Date(2027, 1, 18, 8, 0, 0, 0, time.UTC)
	plan, err = NewPlan(ctx, c, Options{Quota: true, Now: func() time.Time { return now }})
	require.NoError(t, err)
	results := map[string]*Result{}
	for _, r := range plan.Results {
		results[r.Workspace] = r
	}
	assert.Equal(t, "skip", results["gone"].Action)
	assert.Contains(t, results["gone"].Notes[0], "the workspace is gone")
	assert.Equal(t, "attach", results["a"].Action)
	assert.Equal(t, "create", results["b"].Action)
	assert.Equal(t, "skip", results["c"].Action)
	assert.Contains(t, strings.Join(results["c"].Notes, "; "), "resource ceilings kept in the Qos: workspace-c binds mine")
	assert.Equal(t, "skip", results["plain"].Action)
	require.Zero(t, plan.Apply(ctx, c))
	out := &bytes.Buffer{}
	plan.Write(out)
	assert.Contains(t, out.String(), "workspaces: 1 create, 1 attach, 3 skip")

	cfgA := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfgA))
	assert.Equal(t, "b:2027-01-18T08:00:00Z", v1.GetAnnotation(cfgA, v1.PolicyMigratedAtAnnotation))
	assert.Len(t, cfgA.Spec.AllOf.Teams["t1"], 1)
	assert.ElementsMatch(t, []string{"u1", "u2"}, keys(cfgA.Spec.OneOf.Users))
	assert.ElementsMatch(t, []string{"u1", "u2"}, keys(cfgA.Spec.AllOf.Users))

	// A config made for the quota keeps a copy of everything its cluster config binds.
	cfgB := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-b"}, cfgB))
	assert.Equal(t, "b:2027-01-18T08:00:00Z", v1.GetAnnotation(cfgB, v1.PolicyMigratedAtAnnotation))
	assert.Equal(t, "lt", cfgB.Spec.AllOf.Default[0])
	assert.Equal(t, []string{"lt"}, cfgB.Spec.AllOf.Teams["t9"])
	assert.Equal(t, []string{"loose"}, cfgB.Spec.OneOf.Default)
	assert.Len(t, cfgB.Spec.OneOf.Users["u3"], 1)

	diffs, err = Compare(ctx, c, false, true)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	// A rerun does nothing.
	plan, err = NewPlan(ctx, c, Options{Quota: true})
	require.NoError(t, err)
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
	assert.Empty(t, plan.Update)

	// The compare command shows what the policies change.
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfgA))
	cfgA.Spec.OneOf.Users = nil
	require.NoError(t, c.Update(ctx, cfgA))
	diffs, err = Compare(ctx, c, false, true)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	assert.Equal(t, Difference{Workspace: "a user u1", Kind: "*", Rule: policy.RuleMaxResources,
		Legacy: "user{gpu=112}", Policies: "user{gpu=32}"}, diffs[0])
}

func keys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

func useIdentityTeams(t *testing.T) {
	commonconfig.SetValue("auth.mode", commonconfig.AuthModeExternal)
	commonconfig.SetValue("auth.scim.enabled", "true")
	t.Cleanup(func() {
		commonconfig.UnsetValue("auth.mode")
		commonconfig.UnsetValue("auth.scim.enabled")
	})
}

func quotaUser(name, teams string, own map[string]v1.UserQosScope) *v1.User {
	u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if teams != "" {
		v1.SetAnnotation(u, v1.ScimTeamsAnnotation, teams)
	}
	if own != nil {
		u.Spec.Qos = &v1.UserQos{Workspaces: own}
	}
	return u
}

func resultsByWorkspace(plan *QuotaPlan) map[string]*Result {
	out := map[string]*Result{}
	for _, r := range plan.Results {
		out[r.Workspace] = r
	}
	return out
}

func TestQuotaPlanApplyCompare(t *testing.T) {
	useIdentityTeams(t)
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	b := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	plain := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qosA := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{CPU: "64", GPU: "16"},
		MaxRuntime:   map[string]int{string(v1.TrainScope): 3600},
		Teams:        map[string]v1.TeamQosScope{"t1": {MaxResources: &v1.ResourceCap{GPU: "8"}}},
	}}
	u1 := quotaUser("u1", `["t1"]`, map[string]v1.UserQosScope{"a": {
		MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{string(v1.TrainScope): 7200}}})
	u2 := quotaUser("u2", `["t1"]`, nil)
	u3 := quotaUser("u3", "", map[string]v1.UserQosScope{"b": {MaxResources: &v1.ResourceCap{CPU: "4"}}})
	u4 := quotaUser("u4", "", map[string]v1.UserQosScope{"a": {MaxResources: &v1.ResourceCap{GPU: "32"}}})
	u5 := quotaUser("u5", "", map[string]v1.UserQosScope{"a": {MaxResources: &v1.ResourceCap{GPU: "16"}}})
	c := runClient(t, a, b, plain, qosA, u1, u2, u3, u4, u5)
	ctx := context.Background()

	diffs, err := CompareQuota(ctx, c, nil, false)
	require.NoError(t, err)
	assert.NotEmpty(t, diffs, "without policies the quotas differ")

	now := time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC)
	plan, err := NewQuotaPlan(ctx, c, func() time.Time { return now })
	require.NoError(t, err)
	results := resultsByWorkspace(plan)
	assert.Equal(t, "create", results["a"].Action)
	// u5's own ceiling is the default tier; u1 is in a team with a total, so also keeps a personal
	// policy that leaves its own ceiling out of the team total.
	assert.Equal(t, []string{"c1-gpu16-cpu64-train1h", "c1-gpu32-cpu64-train2h", "c1-gpu32-cpu64-train1h",
		"a-u1", "a-team-t1"}, results["a"].Policies)
	assert.Equal(t, "create", results["b"].Action)
	assert.Equal(t, []string{"c1-cpu4"}, results["b"].Policies)
	assert.Equal(t, "skip", results["plain"].Action)
	assert.Len(t, plan.Policies, 6)

	diffs, err = CompareQuota(ctx, c, plan, false)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	require.Zero(t, plan.Apply(ctx, c))
	cfg := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfg))
	assert.Equal(t, "b:2027-01-05T08:00:00Z", v1.GetAnnotation(cfg, v1.PolicyMigratedAtAnnotation))
	assert.Equal(t, []string{"c1-gpu16-cpu64-train1h"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, map[string][]string{"t1": {"a-team-t1"}}, cfg.Spec.AllOf.Teams)
	assert.Equal(t, map[string][]string{"u1": {"c1-gpu32-cpu64-train2h"}, "u4": {"c1-gpu32-cpu64-train1h"}},
		cfg.Spec.AllOf.Users)
	assert.Equal(t, map[string][]string{"u1": {"a-u1"}}, cfg.Spec.OneOf.Users)

	tier := &v1.Policy{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "c1-gpu32-cpu64-train1h"}, tier))
	assert.True(t, tier.IsTier())
	assert.Empty(t, tier.Spec.WorkloadKinds)
	assert.Equal(t, map[string]int{string(v1.TrainScope): 3600}, tier.Spec.Rules.MaxRuntime)
	assert.Equal(t, "c1", v1.GetLabel(tier, v1.PolicyTierClusterLabel))
	assert.Equal(t, "GPU 32 · CPU 64 · Train 1h", v1.GetAnnotation(tier, v1.PolicyDisplayNameAnnotation))

	personal := &v1.Policy{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "a-u1"}, personal))
	assert.True(t, personal.IsPersonal())
	assert.False(t, personal.IsTier())
	assert.Equal(t, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "32"}}, personal.Spec.Rules)
	assert.Equal(t, "u1", v1.GetLabel(personal, v1.PolicyUserLabel))
	assert.Equal(t, "a", v1.GetLabel(personal, v1.PolicyWorkspaceLabel))
	assert.Empty(t, v1.GetAnnotation(personal, v1.PolicyTeamCountedAnnotation))

	diffs, err = CompareQuota(ctx, c, nil, false)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	plan, err = NewQuotaPlan(ctx, c, nil)
	require.NoError(t, err)
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
	assert.Empty(t, plan.Update)
	assert.Equal(t, []string{"already migrated"}, resultsByWorkspace(plan)["a"].Notes)

	writable, err := QuotaWritable(ctx, c, "a", true)
	require.NoError(t, err)
	assert.False(t, writable)
	writable, err = QuotaWritable(ctx, c, "a", false)
	require.NoError(t, err)
	assert.True(t, writable)
	writable, err = QuotaWritable(ctx, c, "plain", true)
	require.NoError(t, err)
	assert.True(t, writable)
}

// TestQuotaPlanKeepsMigratedRuntime verifies a workspace whose timeout ceilings moved to shared
// policies before: they stay bound for every member, the tiers hold the resource ceilings alone,
// and the users' Qos timeouts, which no longer apply, are not moved.
func TestQuotaPlanKeepsMigratedRuntime(t *testing.T) {
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	d := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "d", UID: "uid-d"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	shared := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: MigratedPolicyPrefix + "maxruntime-abc"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): 43200}}}}
	config := func(ws string) *v1.PolicyConfig {
		cfg := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-" + ws},
			Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: ws},
				AllOf: &v1.PolicyBindings{Default: []string{shared.Name}}}}
		MarkMigrated(cfg, v1.PolicyMigratedPhaseA, time.Now())
		MarkRuntimeMigrated(cfg, time.Now())
		return cfg
	}
	qosA := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{string(v1.TrainScope): 3600}}}
	u1 := quotaUser("u1", "", map[string]v1.UserQosScope{"a": {
		MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{string(v1.TrainScope): 7200}}})
	c := runClient(t, a, d, shared, config("a"), config("d"), qosA, u1)
	ctx := context.Background()

	plan, err := NewQuotaPlan(ctx, c, nil)
	require.NoError(t, err)
	results := resultsByWorkspace(plan)
	assert.Equal(t, "attach", results["a"].Action)
	assert.Equal(t, []string{"c1-gpu16", "c1-gpu32"}, results["a"].Policies)
	assert.Equal(t, "skip", results["d"].Action)

	diffs, err := CompareQuota(ctx, c, plan, true)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	require.Zero(t, plan.Apply(ctx, c))
	cfg := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfg))
	assert.Equal(t, []string{shared.Name, "c1-gpu16"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, map[string][]string{"u1": {"c1-gpu32"}}, cfg.Spec.AllOf.Users)
	assert.Nil(t, cfg.Spec.OneOf)
	diffs, err = CompareQuota(ctx, c, nil, true)
	require.NoError(t, err)
	assert.Empty(t, diffs)
}

// A Qos value the Qos API accepted but a policy may not hold leaves the workspace to a person, with no
// policy planned for it.
func TestQuotaPlanRefusesInvalidValues(t *testing.T) {
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	qosA := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{string(v1.TrainScope): 30}}}
	c := runClient(t, a, qosA)
	plan, err := NewQuotaPlan(context.Background(), c, nil)
	require.NoError(t, err)
	r := resultsByWorkspace(plan)["a"]
	assert.Equal(t, "skip", r.Action)
	assert.Contains(t, r.Error, "c1-gpu16-train30s would be refused")
	assert.Empty(t, plan.Policies)
	assert.Empty(t, plan.Create)
}

func TestQuotaPlanLeavesConflictsToPeople(t *testing.T) {
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	legacy := legacyWorkspace()
	qosA := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "16"}}}
	qosWs := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: legacy.Name}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}}}
	cap := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "gpu-cap"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "4"}}}}
	cfg := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-a"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "a"},
			AllOf: &v1.PolicyBindings{Default: []string{"gpu-cap"}}}}
	c := runClient(t, a, legacy, qosA, qosWs, cap, cfg)

	plan, err := NewQuotaPlan(context.Background(), c, nil)
	require.NoError(t, err)
	results := resultsByWorkspace(plan)
	assert.Equal(t, "skip", results["a"].Action)
	assert.Contains(t, results["a"].Error, "workspace-a binds gpu-cap")
	assert.Equal(t, "skip", results[legacy.Name].Action)
	assert.Contains(t, results[legacy.Name].Error, "run phase a first")
	assert.Empty(t, plan.Policies)
	assert.Equal(t, 2, plan.Apply(context.Background(), c))
}

func TestTierName(t *testing.T) {
	hours := func(h int) int { return h * 3600 }
	r := &v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}, MaxRuntime: map[string]int{
		"Authoring": hours(6), "CICD": hours(12), "Infer": hours(6), "Ray": hours(6), "Sandbox": hours(6), "Train": hours(6)}}
	assert.Equal(t, "crusoe-gpu8-rt6h-cicd12h", TierName("crusoe", r))
	assert.Equal(t, "GPU 8 · runtime 6h, CICD 12h", tierDisplayName(r))

	r = &v1.PolicyRules{MaxRuntime: map[string]int{"Train": 5400, "CICD": v1.NoLimit}}
	assert.Equal(t, "c-cicdnolimit-train90m", TierName("c", r))
	assert.Equal(t, "CICD nolimit, Train 90m", tierDisplayName(r))

	partial := &v1.PolicyRules{MaxRuntime: map[string]int{"Train": hours(1), "Infer": hours(1)}}
	withCICD := &v1.PolicyRules{MaxRuntime: map[string]int{"Train": hours(1), "Infer": hours(1), "CICD": hours(1)}}
	assert.Equal(t, "c1-infer1h-train1h", TierName("c1", partial))
	assert.NotEqual(t, TierName("c1", partial), TierName("c1", withCICD))
	assert.Equal(t, "CICD 1h, Infer 1h, Train 1h", tierDisplayName(withCICD))
}

func TestPolicyName(t *testing.T) {
	assert.Equal(t, "ws-alice", PolicyName("ws", "alice"))
	assert.Equal(t, "ws-alice", PersonalPolicyName("ws", "alice"))
	dotted := PolicyName("ws", "a.b")
	assert.True(t, strings.HasPrefix(dotted, "ws-a-b-"), dotted)
	assert.NotEqual(t, dotted, PolicyName("ws", "a-b"))
	long := PolicyName("ws", strings.Repeat("x", 80))
	assert.Len(t, long, 63)
	assert.NotEqual(t, long, PolicyName("ws", strings.Repeat("x", 81)))
}

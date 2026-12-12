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
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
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
	c := runClient(t, a, b, plain, qosA, u1, u2, u3)
	ctx := context.Background()

	diffs, err := CompareQuota(ctx, c, nil, false)
	require.NoError(t, err)
	assert.NotEmpty(t, diffs, "without policies the quotas differ")

	now := time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC)
	plan, err := NewQuotaPlan(ctx, c, func() time.Time { return now })
	require.NoError(t, err)
	results := resultsByWorkspace(plan)
	assert.Equal(t, "create", results["a"].Action)
	assert.Equal(t, []string{"a-default", "a-default-rt-train", "a-u1", "a-u1-rt-train", "a-team-t1"}, results["a"].Policies)
	assert.Equal(t, "create", results["b"].Action)
	assert.Equal(t, []string{"b-u3"}, results["b"].Policies)
	assert.Equal(t, "skip", results["plain"].Action)
	assert.Len(t, plan.Policies, 6)

	diffs, err = CompareQuota(ctx, c, plan, false)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	require.Zero(t, plan.Apply(ctx, c))
	cfg := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfg))
	assert.Equal(t, "b:2027-01-05T08:00:00Z", v1.GetAnnotation(cfg, v1.PolicyMigratedAtAnnotation))
	assert.Equal(t, []string{"a-default", "a-default-rt-train"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, map[string][]string{"t1": {"a-team-t1"}}, cfg.Spec.AllOf.Teams)
	assert.Equal(t, map[string][]string{"u1": {"a-u1", "a-u1-rt-train"}}, cfg.Spec.OneOf.Users)

	personal := &v1.Policy{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "a-u1"}, personal))
	assert.Equal(t, &v1.PolicyTier{Name: "a-default", Personal: true}, personal.Spec.Tier)
	assert.Equal(t, "u1", v1.GetLabel(personal, v1.PolicyUserLabel))
	assert.Equal(t, v1.PolicyTypePersonal, v1.GetLabel(personal, v1.PolicyTypeLabel))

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

// TestQuotaPlanRetiersMigratedRuntime verifies a workspace whose timeout ceilings moved to shared
// policies before: they are replaced by copies in its default tier, and the users' Qos timeouts,
// which no longer apply, are not moved.
func TestQuotaPlanRetiersMigratedRuntime(t *testing.T) {
	a := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	d := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "d", UID: "uid-d"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	seconds := 43200
	shared := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: MigratedPolicyPrefix + "maxruntime-abc"}, Spec: v1.PolicySpec{
		WorkloadKinds: policy.KindsOfScope(v1.TrainScope), Rules: v1.PolicyRules{MaxRuntime: &seconds}}}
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
	assert.Equal(t, []string{"a-default-maxruntime-abc", "a-default", "a-u1"}, results["a"].Policies)
	assert.Contains(t, results["a"].Notes, shared.Name+" replaced by a-default-maxruntime-abc in the default tier")
	assert.Equal(t, "attach", results["d"].Action)

	diffs, err := CompareQuota(ctx, c, plan, true)
	require.NoError(t, err)
	assert.Empty(t, diffs)

	require.Zero(t, plan.Apply(ctx, c))
	kept := &v1.Policy{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: shared.Name}, kept))
	assert.Nil(t, kept.Spec.Tier, "the shared policy is left as it is")
	cfg := &v1.PolicyConfig{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "workspace-a"}, cfg))
	assert.Equal(t, []string{"a-default-maxruntime-abc", "a-default"}, cfg.Spec.AllOf.Default)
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
	assert.Contains(t, r.Error, "a-default-rt-train would be refused")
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

func TestPolicyName(t *testing.T) {
	assert.Equal(t, "ws-alice", PolicyName("ws", "alice"))
	assert.Equal(t, "ws-alice-rt-train", PersonalPolicyName("ws", "alice", v1.TrainScope))
	dotted := PolicyName("ws", "a.b")
	assert.True(t, strings.HasPrefix(dotted, "ws-a-b-"), dotted)
	assert.NotEqual(t, dotted, PolicyName("ws", "a-b"))
	long := PolicyName("ws", strings.Repeat("x", 80))
	assert.Len(t, long, 63)
	assert.NotEqual(t, long, PolicyName("ws", strings.Repeat("x", 81)))
}

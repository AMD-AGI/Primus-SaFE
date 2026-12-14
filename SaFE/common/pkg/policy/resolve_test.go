/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

func gpuTier(name, tier string, personal bool, gpu string) *v1.Policy {
	return tierPolicy(name, tier, personal, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: gpu}})
}

func capPolicy(name string, c v1.ResourceCap) *v1.Policy {
	return testPolicy(name, nil, v1.PolicyRules{MaxResources: &c})
}

func teamTotal(name string, c v1.ResourceCap) *v1.Policy {
	return testPolicy(name, nil, v1.PolicyRules{TeamMaxResources: &c})
}

func effectiveOf(allOf, oneOf *v1.PolicyBindings, policies ...*v1.Policy) *Effective {
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", allOf, oneOf)
	return testIndex([]v1.Workspace{*testWorkspace("ws", "c1")}, []*v1.PolicyConfig{cfg}, policies...).For("ws")
}

// The tier of the most specific level applies: a team over the default, the most generous of several
// teams, the one at oneOf.users over both, lower or higher. Policies that are not tiers still stack.
// Only personal policies make a dimension the user's own.
func TestMaxResourcesTierOverride(t *testing.T) {
	policies := []*v1.Policy{
		gpuTier("basic", "Basic", false, "8"), gpuTier("adv1", "Advanced-1", false, "16"),
		gpuTier("adv2", "Advanced-2", false, "32"), gpuTier("ws-dan", "Basic", true, "4"),
		gpuTier("ws-eve", "Advanced-1", true, "64"), capPolicy("hard", v1.ResourceCap{GPU: "48", CPU: "512"}),
	}
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic", "hard"},
		Teams:   map[string][]string{"t1": {"adv1"}, "t2": {"adv2"}},
	}, &v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}, "eve": {"ws-eve"}, "fay": {"adv2"}}},
		policies...)

	for _, c := range []struct {
		user  string
		teams []string
		gpu   string
		by    string
		own   bool
	}{
		{"alice", nil, "8", "basic", false},
		{"bob", []string{"t1"}, "16", "adv1", false},
		{"carol", []string{"t1", "t2"}, "32", "adv2", false},
		{"dan", []string{"t2"}, "4", "ws-dan", true},
		{"eve", nil, "48", "hard", true},
		{"fay", nil, "32", "adv2", false},
	} {
		got := e.MaxResources(c.user, c.teams)
		assert.Equal(t, c.gpu, got.GPU, c.user)
		assert.Equal(t, c.by, got.GPUBy.Name(), c.user)
		assert.Equal(t, c.own, got.OwnGPU, c.user)
		assert.Equal(t, "512", got.CPU, c.user)
		assert.False(t, got.OwnCPU, c.user)
	}
}

// Each dimension is overridden on its own: a personal tier that sets only the GPU keeps the CPU of the
// default tier, and only the GPU is the user's own.
func TestMaxResourcesPerDimension(t *testing.T) {
	basic := tierPolicy("basic", "Basic", false, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}})
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}}}, basic, gpuTier("ws-dan", "Basic", true, "4"))
	got := e.MaxResources("dan", nil)
	assert.Equal(t, "4", got.GPU)
	assert.Equal(t, "100", got.CPU)
	assert.Equal(t, "basic", got.CPUBy.Name())
	assert.True(t, got.OwnGPU)
	assert.False(t, got.OwnCPU)
}

// A user's personal policies sit on top of the tier the user is given at oneOf.users: what they set
// overrides it, per dimension, and the rest comes from that tier.
func TestPersonalOverChosenTier(t *testing.T) {
	adv := tierPolicy("adv", "Advanced", false, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16", CPU: "200"},
		MaxRuntime: runtimeMap(nil, 7200)})
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"dan": {"adv", "ws-dan"}}},
		tierPolicy("basic", "Basic", false, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}}),
		adv, gpuTier("ws-dan", "Advanced", true, "4"))
	got := e.MaxResources("dan", nil)
	assert.Equal(t, "4", got.GPU)
	assert.Equal(t, "ws-dan", got.GPUBy.Name())
	assert.Equal(t, "200", got.CPU)
	assert.Equal(t, "adv", got.CPUBy.Name())
	seconds, by := e.MaxRuntime("dan", nil, common.PytorchJobKind)
	assert.Equal(t, 7200, seconds)
	assert.Equal(t, "adv", by.Name())
}

// A policy of oneOf that is not a tier raises the ceiling of allOf and -1 lifts it.
func TestMaxResourcesOneOfRaises(t *testing.T) {
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"u": {"more"}, "v": {"lift"}}},
		gpuTier("basic", "Basic", false, "8"), capPolicy("more", v1.ResourceCap{GPU: "24"}),
		capPolicy("lift", v1.ResourceCap{GPU: v1.NoLimitStr}))
	assert.Equal(t, "24", e.MaxResources("u", nil).GPU)
	assert.Equal(t, "", e.MaxResources("v", nil).GPU)
	assert.Equal(t, "8", e.MaxResources("w", nil).GPU)
}

// A team total applies to its members except in the dimensions of their own ceiling, as with the Qos.
func TestTeamTotals(t *testing.T) {
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic"},
		Teams: map[string][]string{
			"t1": {"t1-total", "t1-gpu"},
			"t2": {"t2-total"},
		},
	}, &v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}}},
		gpuTier("basic", "Basic", false, "8"), gpuTier("ws-dan", "Basic", true, "4"),
		teamTotal("t1-total", v1.ResourceCap{GPU: "64", CPU: "1000"}), teamTotal("t1-gpu", v1.ResourceCap{GPU: "48"}),
		teamTotal("t2-total", v1.ResourceCap{GPU: "16"}))

	own := e.MaxResources("bob", []string{"t1", "t2"})
	got := e.TeamTotals("bob", []string{"t1", "t2"}, own)
	require.Len(t, got, 2)
	assert.Equal(t, TeamTotal{Team: "t1", GPU: "48", CPU: "1000"}, stripBounds(got[0]))
	assert.Equal(t, "t1-gpu", got[0].GPUBy.Name())
	assert.Equal(t, TeamTotal{Team: "t2", GPU: "16"}, stripBounds(got[1]))

	own = e.MaxResources("dan", []string{"t1", "t2"})
	got = e.TeamTotals("dan", []string{"t1", "t2"}, own)
	require.Len(t, got, 1)
	assert.Equal(t, TeamTotal{Team: "t1", CPU: "1000"}, stripBounds(got[0]))

	// Personal values a workspace manager set still count against the team totals.
	v1.SetAnnotation(e.Policies["ws-dan"], v1.PolicyTeamCountedAnnotation, v1.TrueStr)
	own = e.MaxResources("dan", []string{"t1", "t2"})
	assert.False(t, own.OwnGPU)
	got = e.TeamTotals("dan", []string{"t1", "t2"}, own)
	require.Len(t, got, 2)
	assert.Equal(t, TeamTotal{Team: "t1", GPU: "48", CPU: "1000"}, stripBounds(got[0]))

	limits, teams := e.Quota("bob", []string{"t2"}, string(v1.TrainScope))
	assert.Equal(t, qos.Limits{GPU: "8"}, limits)
	assert.Equal(t, []qos.TeamLimit{{Team: "t2", GPU: "16"}}, teams)
}

func stripBounds(t TeamTotal) TeamTotal {
	t.CPUBy, t.MemoryBy, t.GPUBy = nil, nil, nil
	return t
}

// The other per-person rules follow the same override: idle time and the timeout ceiling of a tier at
// oneOf.users replace the tiers of allOf, and a privilege still raises them.
func TestRuleBoundsForOtherRules(t *testing.T) {
	rt := func(name, tier string, personal bool, seconds int) *v1.Policy {
		return tierPolicy(name, tier, personal, v1.PolicyRules{MaxRuntime: runtimeMap(nil, seconds)})
	}
	idle := func(name, tier, value string) *v1.Policy {
		return tierPolicy(name, tier, false, v1.PolicyRules{IdleTime: value})
	}
	week := 7 * 24 * 3600
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic-rt", "basic-idle"},
		Teams:   map[string][]string{"t1": {"adv-rt", "adv-idle"}},
	}, &v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}, "eve": {"long"}}},
		rt("basic-rt", "Basic", false, 86400), idle("basic-idle", "Basic", "1h"),
		rt("adv-rt", "Advanced", false, 172800), idle("adv-idle", "Advanced", "4h"),
		rt("ws-dan", "Basic", true, 3600),
		privilegePolicy("long", v1.PolicyRules{MaxRuntime: runtimeMap(nil, week)}))

	kind := common.PytorchJobKind
	seconds, b := e.MaxRuntime("alice", nil, kind)
	assert.Equal(t, 86400, seconds)
	assert.Equal(t, "basic-rt", b.Name())
	seconds, _ = e.MaxRuntime("bob", []string{"t1"}, kind)
	assert.Equal(t, 172800, seconds)
	seconds, b = e.MaxRuntime("dan", []string{"t1"}, kind)
	assert.Equal(t, 3600, seconds)
	assert.Equal(t, "ws-dan", b.Name())
	seconds, b = e.MaxRuntime("eve", []string{"t1"}, kind)
	assert.Equal(t, week, seconds)
	assert.Equal(t, "long", b.Name())

	value, _ := e.IdleTime("bob", []string{"t1"}, common.SandboxKind)
	assert.Equal(t, "4h", value)
	value, _ = e.IdleTime("alice", nil, common.SandboxKind)
	assert.Equal(t, "1h", value)
}

// A tier is one policy: a position takes one shared tier, and a user's personal policies may sit
// next to it as long as no two of them set the same rule for the same kind.
func TestTierPosition(t *testing.T) {
	adv := tierPolicy("adv", "Advanced", false, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"},
		MaxRuntime: map[string]int{string(v1.TrainScope): 172800}})
	other := gpuTier("basic", "Basic", false, "8")
	own := tierPolicy("ws-dan", "Advanced", true, v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): 3600}})
	idle := tierPolicy("ws-dan-idle", "Advanced", true, v1.PolicyRules{IdleTime: "2h"})
	idle.Spec.WorkloadKinds = []string{common.SandboxKind}
	clash := tierPolicy("ws-dan-2", "Advanced", true, v1.PolicyRules{MaxRuntime: map[string]int{
		string(v1.TrainScope): 7200, string(v1.InferScope): 7200}})
	lookup := func(name string) *v1.Policy {
		return map[string]*v1.Policy{"adv": adv, "basic": other, "ws-dan": own, "ws-dan-idle": idle, "ws-dan-2": clash}[name]
	}
	opts := ValidateOptions{PhaseB: true}
	ok := testConfig(v1.PolicyTargetWorkspace, "ws", nil, &v1.PolicyBindings{
		Users: map[string][]string{"dan": {"adv", "ws-dan", "ws-dan-idle"}},
	})
	assert.Empty(t, ValidateConfig(ok, lookup, opts))

	overlap := testConfig(v1.PolicyTargetWorkspace, "ws", nil, &v1.PolicyBindings{
		Users: map[string][]string{"dan": {"ws-dan", "ws-dan-2"}},
	})
	assert.Contains(t, errorText(ValidateConfig(overlap, lookup, opts)), "personal policies ws-dan and ws-dan-2 both set maxRuntime")

	two := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Teams: map[string][]string{"t": {"adv", "basic"}}}, nil)
	assert.Contains(t, errorText(ValidateConfig(two, lookup, opts)), "binds more than one tier (adv, basic)")
}

// OwnCeilings reads the Qos until workload.policy_quota_enable, then the policies alone with the teams
// recorded on the user.
func TestOwnCeilingsSwitch(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	commonconfig.SetValue("auth.mode", string(commonconfig.AuthModeExternal))
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")

	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "bob"}}
	v1.SetAnnotation(user, v1.ScimTeamsAnnotation, `["t1"]`)
	q := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "2"}}}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{
		Default: []string{"basic"},
		Teams:   map[string][]string{"t1": {"adv"}},
	}, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), user, q, cfg,
		gpuTier("basic", "Basic", false, "8"), gpuTier("adv", "Advanced", false, "16")).Build()
	ctx := context.Background()

	limits, _, err := OwnCeilings(ctx, c, "bob", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "2", limits.GPU)

	commonconfig.SetValue("workload.policy_quota_enable", "true")
	defer commonconfig.UnsetValue("workload.policy_quota_enable")
	limits, _, err = OwnCeilings(ctx, c, "bob", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "2", limits.GPU, "a workspace not migrated keeps its Qos")

	v1.SetAnnotation(cfg, v1.PolicyMigratedAtAnnotation, v1.PolicyMigratedPhaseB+":2026-12-15T08:00:00Z")
	require.NoError(t, c.Update(ctx, cfg))
	limits, _, err = OwnCeilings(ctx, c, "bob", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "16", limits.GPU)
	limits, _, err = OwnCeilings(ctx, c, "nobody", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "8", limits.GPU)
}

// The low utilization checks of several teams cannot be ordered: one stays in allOf and the others go
// to oneOf, so a workload is idle only when every team's tier finds it idle. A disabled one wins.
func TestLowUtilizationOfSeveralTeams(t *testing.T) {
	check := func(name string, threshold int) *v1.Policy {
		return tierPolicy(name, name, false, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Rules: []v1.LowUtilizationRule{{Threshold: threshold, Window: "1h"}}}})
	}
	off := tierPolicy("off", "off", false, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}})
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic"},
		Teams:   map[string][]string{"t1": {"a20"}, "t2": {"b5"}, "t3": {"off"}},
	}, nil, check("basic", 30), check("a20", 20), check("b5", 5), off)

	set := e.LowUtilization("bob", []string{"t1", "t2"}, common.PytorchJobKind)
	require.NotNil(t, set)
	require.Len(t, set.AllOf, 1)
	require.Len(t, set.OneOf, 1)
	assert.ElementsMatch(t, []string{"a20", "b5"}, []string{set.AllOf[0].Name(), set.OneOf[0].Name()})

	// The one in allOf acts on an idle workload: in dry run before enforced, then the longer notice,
	// whatever the team names.
	e.Policies["b5"].Spec.Rules.LowUtilization.DryRun = true
	set = e.LowUtilization("bob", []string{"t1", "t2"}, common.PytorchJobKind)
	assert.Equal(t, "b5", set.AllOf[0].Name())
	e.Policies["b5"].Spec.Rules.LowUtilization.DryRun = false
	e.Policies["a20"].Spec.Rules.LowUtilization.NotifyBefore = "2h"
	e.Policies["b5"].Spec.Rules.LowUtilization.NotifyBefore = "4h"
	set = e.LowUtilization("bob", []string{"t1", "t2"}, common.PytorchJobKind)
	assert.Equal(t, "b5", set.AllOf[0].Name())
	assert.Nil(t, e.LowUtilization("carol", []string{"t1", "t3"}, common.PytorchJobKind))
	set = e.LowUtilization("alice", nil, common.PytorchJobKind)
	require.NotNil(t, set)
	assert.Equal(t, "basic", set.AllOf[0].Name())
	assert.Empty(t, set.OneOf)
}

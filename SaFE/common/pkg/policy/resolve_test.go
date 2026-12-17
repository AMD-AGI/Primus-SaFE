/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
)

func gpuTier(name, gpu string) *v1.Policy {
	return tierPolicy(name, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: gpu}})
}

func gpuPersonal(user, gpu string) *v1.Policy {
	return personalTestPolicy("ws", user, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: gpu}})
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

// The tier of the most specific level of allOf applies: a team over the default, the most generous
// of several teams, the one at allOf.users over both, lower or higher. Policies that are not tiers
// still stack. A personal policy at oneOf.users raises the result, past the hard limits too, and
// makes the dimensions it sets the user's own.
func TestMaxResourcesTierOverride(t *testing.T) {
	policies := []*v1.Policy{
		gpuTier("basic", "8"), gpuTier("adv1", "16"), gpuTier("adv2", "32"), gpuTier("low", "4"),
		gpuPersonal("eve", "64"), capPolicy("hard", v1.ResourceCap{GPU: "48", CPU: "512"}),
	}
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic", "hard"},
		Teams:   map[string][]string{"t1": {"adv1"}, "t2": {"adv2"}},
		Users:   map[string][]string{"dan": {"low"}, "fay": {"adv2"}},
	}, &v1.PolicyBindings{Users: map[string][]string{"eve": {"ws-eve"}}},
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
		{"dan", []string{"t2"}, "4", "low", false},
		{"eve", nil, "64", "ws-eve", true},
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

// Each dimension is decided on its own: a personal policy that sets only the GPU keeps the CPU of the
// tier, and only the GPU is the user's own.
func TestMaxResourcesPerDimension(t *testing.T) {
	basic := tierPolicy("basic", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}})
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}}}, basic, gpuPersonal("dan", "16"))
	got := e.MaxResources("dan", nil)
	assert.Equal(t, "16", got.GPU)
	assert.Equal(t, "100", got.CPU)
	assert.Equal(t, "basic", got.CPUBy.Name())
	assert.True(t, got.OwnGPU)
	assert.False(t, got.OwnCPU)
}

// A personal policy only relaxes the tier bound for the user at allOf.users: a lower value does not
// lower it.
func TestPersonalOnlyRelaxes(t *testing.T) {
	adv := tierPolicy("adv", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16", CPU: "200"},
		MaxRuntime: runtimeMap(nil, 7200)})
	own := personalTestPolicy("ws", "dan", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "4"},
		MaxRuntime: runtimeMap(nil, 3600)})
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}, Users: map[string][]string{"dan": {"adv"}}},
		&v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}}},
		tierPolicy("basic", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}}), adv, own)
	got := e.MaxResources("dan", nil)
	assert.Equal(t, "16", got.GPU)
	assert.Equal(t, "adv", got.GPUBy.Name())
	assert.Equal(t, "200", got.CPU)
	seconds, by := e.MaxRuntime("dan", nil, common.PytorchJobKind)
	assert.Equal(t, 7200, seconds)
	assert.Equal(t, "adv", by.Name())
}

// A policy of oneOf that is not a tier raises the ceiling of allOf and -1 lifts it.
func TestMaxResourcesOneOfRaises(t *testing.T) {
	e := effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"u": {"more"}, "v": {"lift"}}},
		gpuTier("basic", "8"), capPolicy("more", v1.ResourceCap{GPU: "24"}),
		capPolicy("lift", v1.ResourceCap{GPU: v1.NoLimitStr}))
	assert.Equal(t, "24", e.MaxResources("u", nil).GPU)
	assert.Equal(t, "", e.MaxResources("v", nil).GPU)
	assert.Equal(t, "8", e.MaxResources("w", nil).GPU)
}

// A team total applies to its members except in the dimensions of their own ceiling.
func TestTeamTotals(t *testing.T) {
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic"},
		Teams: map[string][]string{
			"t1": {"t1-total", "t1-gpu"},
			"t2": {"t2-total"},
		},
	}, &v1.PolicyBindings{Users: map[string][]string{"dan": {"ws-dan"}}},
		gpuTier("basic", "8"), gpuPersonal("dan", "12"),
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

	limits, teams := e.Quota("bob", []string{"t2"}, string(v1.TrainScope))
	assert.Equal(t, quota.Limits{GPU: "8"}, limits)
	assert.Equal(t, []quota.TeamLimit{{Team: "t2", GPU: "16"}}, teams)
}

func stripBounds(t TeamTotal) TeamTotal {
	t.CPUBy, t.MemoryBy, t.GPUBy = nil, nil, nil
	return t
}

// The other per-person rules follow the same override: the idle time and the timeout ceiling of a
// tier at allOf.users replace the tiers of the default and the teams, and a personal policy raises
// them, -1 lifting them.
func TestRuleBoundsForOtherRules(t *testing.T) {
	tier := func(name string, seconds int, idle string) *v1.Policy {
		return tierPolicy(name, v1.PolicyRules{MaxRuntime: runtimeMap(nil, seconds), IdleTime: idle})
	}
	week := 7 * 24 * 3600
	e := effectiveOf(&v1.PolicyBindings{
		Default: []string{"basic"},
		Teams:   map[string][]string{"t1": {"adv"}},
		Users:   map[string][]string{"dan": {"short"}},
	}, &v1.PolicyBindings{Users: map[string][]string{"eve": {"ws-eve"}, "fay": {"ws-fay"}}},
		tier("basic", 86400, "1h"), tier("adv", 172800, "4h"), tier("short", 3600, "30m"),
		personalTestPolicy("ws", "eve", v1.PolicyRules{MaxRuntime: runtimeMap(nil, week), IdleTime: v1.NoLimitStr}),
		personalTestPolicy("ws", "fay", v1.PolicyRules{IdleTime: "10m"}))

	kind := common.PytorchJobKind
	seconds, b := e.MaxRuntime("alice", nil, kind)
	assert.Equal(t, 86400, seconds)
	assert.Equal(t, "basic", b.Name())
	seconds, _ = e.MaxRuntime("bob", []string{"t1"}, kind)
	assert.Equal(t, 172800, seconds)
	seconds, b = e.MaxRuntime("dan", []string{"t1"}, kind)
	assert.Equal(t, 3600, seconds)
	assert.Equal(t, "short", b.Name())
	seconds, b = e.MaxRuntime("eve", []string{"t1"}, kind)
	assert.Equal(t, week, seconds)
	assert.Equal(t, "ws-eve", b.Name())

	for _, c := range []struct {
		user  string
		teams []string
		want  string
	}{
		{"alice", nil, "1h"}, {"bob", []string{"t1"}, "4h"}, {"dan", []string{"t1"}, "30m"},
		{"eve", nil, ""}, {"fay", nil, "1h"},
	} {
		value, _ := e.IdleTime(c.user, c.teams, common.SandboxKind)
		assert.Equal(t, c.want, value, c.user)
	}
}

// OwnCeilings takes the ceilings from the policies, with the teams recorded on the user.
func TestOwnCeilings(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	commonconfig.SetValue("auth.mode", string(commonconfig.AuthModeExternal))
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")

	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "bob"}}
	v1.SetAnnotation(user, v1.ScimTeamsAnnotation, `["t1"]`)
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{
		Default: []string{"basic"},
		Teams:   map[string][]string{"t1": {"adv"}},
	}, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), user, cfg,
		gpuTier("basic", "8"), gpuTier("adv", "16")).Build()
	ctx := context.Background()

	limits, _, err := OwnCeilings(ctx, c, "bob", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "16", limits.GPU)
	limits, _, err = OwnCeilings(ctx, c, "nobody", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "8", limits.GPU)
	limits, _, err = OwnCeilings(ctx, c, "bob", "gone", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Empty(t, limits.GPU)
}

// Ceilings fills the members of each team total, and every read failure comes back as an error.
func TestCeilings(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	commonconfig.SetValue("auth.mode", string(commonconfig.AuthModeExternal))
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")

	member := func(name string) *v1.User {
		u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}}
		v1.SetAnnotation(u, v1.ScimTeamsAnnotation, `["t1"]`)
		return u
	}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{
		Default: []string{"basic"},
		Teams:   map[string][]string{"t1": {"t1-total"}},
	}, nil)
	total := tierPolicy("t1-total", v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "32"}})
	objs := []client.Object{testWorkspace("ws", "c1"), member("bob"), member("carol"), cfg, gpuTier("basic", "8"), total}
	ctx := context.Background()

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	limits, teams, err := Ceilings(ctx, c, "bob", "ws", string(v1.TrainScope))
	require.NoError(t, err)
	assert.Equal(t, "8", limits.GPU)
	require.Len(t, teams, 1)
	assert.Equal(t, "t1", teams[0].Team)
	assert.Equal(t, "32", teams[0].GPU)
	assert.Equal(t, []string{"bob", "carol"}, teams[0].Members)

	boom := errors.New("boom")
	failing := func(get func(client.Object) bool, list bool) client.Reader {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if get != nil && get(obj) {
						return boom
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
					if _, ok := l.(*v1.UserList); ok && list {
						return boom
					}
					return c.List(ctx, l, opts...)
				},
			}).Build()
	}
	isConfig := func(o client.Object) bool { _, ok := o.(*v1.PolicyConfig); return ok }
	isUser := func(o client.Object) bool { _, ok := o.(*v1.User); return ok }
	for name, r := range map[string]client.Reader{
		"config":  failing(isConfig, false),
		"user":    failing(isUser, false),
		"members": failing(nil, true),
	} {
		limits, teams, err := Ceilings(ctx, r, "bob", "ws", string(v1.TrainScope))
		assert.ErrorIs(t, err, boom, name)
		assert.Empty(t, limits, name)
		assert.Empty(t, teams, name)
	}
}

// The low utilization checks of several teams cannot be ordered: one stays in allOf and the others go
// to oneOf, so a workload is idle only when every team's tier finds it idle. A disabled one wins.
func TestLowUtilizationOfSeveralTeams(t *testing.T) {
	check := func(name string, threshold int) *v1.Policy {
		return tierPolicy(name, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Rules: []v1.LowUtilizationRule{{Threshold: threshold, Window: "1h"}}}})
	}
	off := tierPolicy("off", v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}})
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

	// A personal exemption at oneOf.users lifts the check.
	e = effectiveOf(&v1.PolicyBindings{Default: []string{"basic"}},
		&v1.PolicyBindings{Users: map[string][]string{"han": {"ws-han"}}}, check("basic", 30),
		personalTestPolicy("ws", "han", v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}}))
	assert.Nil(t, e.LowUtilization("han", nil, common.PytorchJobKind))
	assert.NotNil(t, e.LowUtilization("alice", nil, common.PytorchJobKind))
}

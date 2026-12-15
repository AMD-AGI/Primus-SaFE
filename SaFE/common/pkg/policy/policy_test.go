/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

func testLowUtil(threshold int) *v1.LowUtilizationPolicy {
	return &v1.LowUtilizationPolicy{
		Mode:  v1.LowUtilizationAverage,
		Rules: []v1.LowUtilizationRule{{Threshold: threshold, Window: "1h"}},
	}
}

func testPolicy(name string, kinds []string, rules v1.PolicyRules) *v1.Policy {
	return &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.PolicySpec{WorkloadKinds: kinds, Rules: rules},
	}
}

func testWorkspace(name, cluster string) *v1.Workspace {
	return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Cluster: cluster}}
}

func testConfig(kind v1.PolicyTargetKind, name string, allOf, oneOf *v1.PolicyBindings) *v1.PolicyConfig {
	return &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(kind, name)},
		Spec: v1.PolicyConfigSpec{
			Target: v1.PolicyTarget{Kind: kind, Name: name},
			AllOf:  allOf,
			OneOf:  oneOf,
		},
	}
}

func testIndex(ws []v1.Workspace, configs []*v1.PolicyConfig, policies ...*v1.Policy) *Index {
	cs := make([]v1.PolicyConfig, 0, len(configs))
	for _, c := range configs {
		cs = append(cs, *c)
	}
	ps := make([]v1.Policy, 0, len(policies))
	for _, p := range policies {
		ps = append(ps, *p)
	}
	return NewIndex(ws, cs, ps)
}

func names(bounds []Bound) []string {
	out := []string{}
	for _, b := range bounds {
		out = append(out, b.Name()+"@"+string(b.Set)+"."+b.LevelName())
	}
	return out
}

func TestEffectiveConfigChoice(t *testing.T) {
	lt := testPolicy("lt", []string{common.PytorchJobKind}, v1.PolicyRules{LowUtilization: testLowUtil(10)})
	cluster := testConfig(v1.PolicyTargetCluster, "c1", &v1.PolicyBindings{Default: []string{"lt"}}, nil)
	own := testConfig(v1.PolicyTargetWorkspace, "own", &v1.PolicyBindings{Default: []string{"missing"}}, nil)
	legacy := testWorkspace("legacy", "c1")
	legacy.Spec.LowUtilization = map[v1.WorkspaceScope]v1.LowUtilizationPolicy{v1.TrainScope: *testLowUtil(5)}
	x := testIndex([]v1.Workspace{*testWorkspace("plain", "c1"), *testWorkspace("own", "c1"), *legacy,
		*testWorkspace("lonely", "c2")}, []*v1.PolicyConfig{cluster, own}, lt)

	e := x.For("plain")
	assert.Equal(t, e.Source, SourceCluster)
	assert.Equal(t, e.ConfigName(), "cluster-c1")
	assert.True(t, e.LowUtilization("u1", nil, common.PytorchJobKind) != nil)

	// The workspace's own config replaces the cluster's, even when it binds nothing that exists.
	e = x.For("own")
	assert.Equal(t, e.Source, SourceWorkspace)
	assert.Equal(t, e.Missing, []string{"missing"})
	assert.True(t, e.LowUtilization("u1", nil, common.PytorchJobKind) == nil)

	// Legacy fields act as the workspace's config, also replacing the cluster's.
	e = x.For("legacy")
	assert.Equal(t, e.Source, SourceLegacy)
	set := e.LowUtilization("u1", nil, common.UnifiedJobKind)
	assert.True(t, set != nil)
	assert.Equal(t, set.AllOf[0].Name(), "legacy-lowutilization-train")
	assert.Equal(t, set.AllOf[0].Policy.Spec.Rules.LowUtilization.EffectiveRules()[0].Threshold, 5)
	assert.True(t, e.LowUtilization("u1", nil, common.DeploymentKind) == nil)

	assert.Equal(t, x.For("lonely").Source, SourceNone)
	assert.Equal(t, x.For("gone").Source, SourceNone)
}

func TestMatchedLevelsAndKinds(t *testing.T) {
	ps := []*v1.Policy{
		testPolicy("all", nil, v1.PolicyRules{IdleTime: "1h"}),
		testPolicy("pt", []string{common.PytorchJobKind}, v1.PolicyRules{IdleTime: "1h"}),
		testPolicy("team", nil, v1.PolicyRules{IdleTime: "1h"}),
		testPolicy("mine", nil, v1.PolicyRules{IdleTime: "1h"}),
	}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"all", "pt"}, Teams: map[string][]string{"t1": {"team"}}},
		&v1.PolicyBindings{Users: map[string][]string{"u1": {"mine"}}})
	e := testIndex([]v1.Workspace{*testWorkspace("ws", "")}, []*v1.PolicyConfig{cfg}, ps...).For("ws")

	allOf, oneOf := e.Matched("u1", []string{"t1", "t1"}, common.PytorchJobKind)
	assert.Equal(t, names(allOf), []string{"all@allOf.default", "pt@allOf.default", "team@allOf.team:t1"})
	assert.Equal(t, names(oneOf), []string{"mine@oneOf.user"})

	allOf, oneOf = e.Matched("u2", nil, common.DeploymentKind)
	assert.Equal(t, names(allOf), []string{"all@allOf.default"})
	assert.Equal(t, names(oneOf), []string{})
}

func TestLowUtilizationSet(t *testing.T) {
	ps := []*v1.Policy{
		testPolicy("lt", []string{common.PytorchJobKind}, v1.PolicyRules{LowUtilization: testLowUtil(10)}),
		testPolicy("off", nil, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}}),
		testPolicy("loose", nil, v1.PolicyRules{LowUtilization: testLowUtil(2)}),
		testPolicy("idle", nil, v1.PolicyRules{IdleTime: "1h"}),
	}
	ws := []v1.Workspace{*testWorkspace("a", ""), *testWorkspace("b", ""), *testWorkspace("c", ""), *testWorkspace("d", "")}
	configs := []*v1.PolicyConfig{
		// A disabled policy in allOf always passes: lt still applies.
		testConfig(v1.PolicyTargetWorkspace, "a", &v1.PolicyBindings{Default: []string{"off", "lt", "idle"}}, nil),
		// A disabled policy in oneOf passes the rule: nothing is checked.
		testConfig(v1.PolicyTargetWorkspace, "b", &v1.PolicyBindings{Default: []string{"lt"}},
			&v1.PolicyBindings{Default: []string{"off"}}),
		// oneOf alone never stops anything.
		testConfig(v1.PolicyTargetWorkspace, "c", nil, &v1.PolicyBindings{Default: []string{"loose"}}),
		testConfig(v1.PolicyTargetWorkspace, "d", &v1.PolicyBindings{Default: []string{"lt"}},
			&v1.PolicyBindings{Default: []string{"loose", "idle"}}),
	}
	x := testIndex(ws, configs, ps...)

	set := x.For("a").LowUtilization("u1", nil, common.PytorchJobKind)
	assert.Equal(t, names(set.AllOf), []string{"lt@allOf.default"})
	assert.Equal(t, set.Config, "workspace-a")
	assert.True(t, x.For("a").LowUtilization("u1", nil, common.DeploymentKind) == nil)
	assert.True(t, x.For("b").LowUtilization("u1", nil, common.PytorchJobKind) == nil)
	assert.True(t, x.For("c").LowUtilization("u1", nil, common.PytorchJobKind) == nil)
	set = x.For("d").LowUtilization("u1", nil, common.PytorchJobKind)
	assert.Equal(t, names(set.AllOf), []string{"lt@allOf.default"})
	assert.Equal(t, names(set.OneOf), []string{"loose@oneOf.default"})
}

func TestIdleTimeMerge(t *testing.T) {
	ps := []*v1.Policy{
		testPolicy("2h", []string{common.SandboxKind}, v1.PolicyRules{IdleTime: "2h"}),
		testPolicy("30m", nil, v1.PolicyRules{IdleTime: "30m"}),
		testPolicy("8h", []string{common.SandboxKind}, v1.PolicyRules{IdleTime: "8h"}),
		testPolicy("4h", []string{common.SandboxKind}, v1.PolicyRules{IdleTime: "4h"}),
		testPolicy("none", []string{common.SandboxKind}, v1.PolicyRules{IdleTime: v1.NoLimitStr}),
	}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"none", "2h", "30m"}},
		&v1.PolicyBindings{Users: map[string][]string{"u1": {"4h", "8h"}, "u2": {"4h", "none"}}})
	e := testIndex([]v1.Workspace{*testWorkspace("ws", "")}, []*v1.PolicyConfig{cfg}, ps...).For("ws")

	value, b := e.IdleTime("u0", nil, common.SandboxKind)
	assert.Equal(t, value, "30m")
	assert.Equal(t, b.Name(), "30m")
	value, b = e.IdleTime("u1", nil, common.SandboxKind)
	assert.Equal(t, value, "8h")
	assert.Equal(t, b.Set, SetOneOf)
	value, b = e.IdleTime("u2", nil, common.SandboxKind)
	assert.Equal(t, value, "")
	assert.Equal(t, b.Name(), "none")
	value, b = e.IdleTime("u0", nil, common.DeploymentKind)
	assert.Equal(t, value, "")
	assert.True(t, b == nil)
}

func TestLoadReadsWhatApplies(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	lt := testPolicy("lt", nil, v1.PolicyRules{LowUtilization: testLowUtil(10)})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), lt,
		testConfig(v1.PolicyTargetCluster, "c1", &v1.PolicyBindings{Default: []string{"lt", "gone"}}, nil)).Build()

	missing := testutil.ToFloat64(MissingPolicyTotal.WithLabelValues("ws"))
	e, err := Load(context.Background(), c, "ws")
	require.NoError(t, err)
	assert.Equal(t, e.Source, SourceCluster)
	assert.Equal(t, e.Missing, []string{"gone"})
	assert.True(t, e.Policies["lt"] != nil)
	assert.Equal(t, testutil.ToFloat64(MissingPolicyTotal.WithLabelValues("ws")), missing+1)

	e, err = Load(context.Background(), c, "nope")
	require.NoError(t, err)
	assert.Equal(t, e.Source, SourceNone)
}

func TestLoadErrorsAreCounted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	boom := errors.New("boom")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1.PolicyConfig); ok {
					return boom
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return boom
			},
		}).Build()

	ws, all := LoadErrorsTotal.WithLabelValues("ws"), LoadErrorsTotal.WithLabelValues("")
	beforeWs, beforeAll := testutil.ToFloat64(ws), testutil.ToFloat64(all)
	_, err := Load(context.Background(), c, "ws")
	assert.ErrorIs(t, err, boom)
	_, err = LoadIndex(context.Background(), c)
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, testutil.ToFloat64(ws), beforeWs+1)
	assert.Equal(t, testutil.ToFloat64(all), beforeAll+1)

	// A workspace that does not exist is not a failure.
	_, err = Load(context.Background(), c, "nope")
	require.NoError(t, err)
	assert.Zero(t, testutil.ToFloat64(LoadErrorsTotal.WithLabelValues("nope")))
}

// A workspace whose Qos still sets ceilings is counted until its config is marked migrated; the
// decision ignores the Qos either way.
func TestUnmigratedQosIsCounted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	qosOf := func(name string) *v1.Qos {
		return &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.QosSpec{
			MaxResources: &v1.ResourceCap{GPU: "8"}, MaxRuntime: map[string]int{string(v1.TrainScope): 3600}}}
	}
	migrated := testConfig(v1.PolicyTargetWorkspace, "done", &v1.PolicyBindings{}, nil)
	v1.SetAnnotation(migrated, v1.PolicyMigratedAtAnnotation, v1.PolicyMigratedPhaseB+":2026-12-15T00:00:00Z")
	phaseA := testConfig(v1.PolicyTargetWorkspace, "half", &v1.PolicyBindings{}, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		testWorkspace("old", "c1"), qosOf("old"),
		testWorkspace("half", "c1"), phaseA, qosOf("half"),
		testWorkspace("done", "c1"), migrated, qosOf("done"),
		testWorkspace("empty", "c1")).Build()
	ctx := context.Background()

	for _, ws := range []string{"old", "half"} {
		before := testutil.ToFloat64(UnmigratedTotal.WithLabelValues(ws))
		limits, teams, err := OwnCeilings(ctx, c, "u", ws, string(v1.TrainScope))
		require.NoError(t, err)
		assert.Equal(t, limits, qos.Limits{})
		assert.Empty(t, teams)
		seconds, _, err := RuntimeCeiling(ctx, c, "u", ws, common.PytorchJobKind)
		require.NoError(t, err)
		assert.Zero(t, seconds)
		assert.Equal(t, testutil.ToFloat64(UnmigratedTotal.WithLabelValues(ws)), before+2, ws)
	}
	for _, ws := range []string{"done", "empty"} {
		_, _, err := OwnCeilings(ctx, c, "u", ws, string(v1.TrainScope))
		require.NoError(t, err)
		_, _, err = RuntimeCeiling(ctx, c, "u", ws, common.PytorchJobKind)
		require.NoError(t, err)
		assert.Zero(t, testutil.ToFloat64(UnmigratedTotal.WithLabelValues(ws)), ws)
	}
}

func TestLowUtilRecordRoundTrip(t *testing.T) {
	set := &LowUtilSet{Source: SourceCluster, Config: "cluster-c1"}
	b := Bound{Policy: testPolicy("lt", nil, v1.PolicyRules{LowUtilization: testLowUtil(10)}), Set: SetAllOf,
		Level: LevelTeam, Key: "t1"}
	r := NewLowUtilRecord(set, b)
	assert.Equal(t, r.Level, "team:t1")
	w := &v1.Workload{}
	v1.SetAnnotation(w, v1.WorkloadLowUtilPolicyAnnotation, r.Encode())
	got := ReadLowUtilRecord(w)
	assert.True(t, got.SameAs(r))
	assert.Equal(t, got.LowUtilization().Rules[0].Threshold, 10)
}

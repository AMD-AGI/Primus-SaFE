/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// runtimeMap returns the same timeout for the scopes of the kinds, every scope for none.
func runtimeMap(kinds []string, seconds int) map[string]int {
	out := map[string]int{}
	if len(kinds) == 0 {
		for _, scope := range RuntimeScopes() {
			out[scope] = seconds
		}
		return out
	}
	for _, kind := range kinds {
		out[string(ScopeOfKind(kind))] = seconds
	}
	return out
}

func runtimePolicy(name string, kinds []string, seconds int) *v1.Policy {
	return testPolicy(name, kinds, v1.PolicyRules{MaxRuntime: runtimeMap(kinds, seconds)})
}

func TestMaxRuntimeByScope(t *testing.T) {
	ws := []v1.Workspace{*testWorkspace("ws", "c1")}
	tiered := testPolicy("tiered", nil, v1.PolicyRules{MaxRuntime: map[string]int{
		string(v1.TrainScope): 21600, string(v1.CICDScope): 43200}})
	short := testPolicy("short", nil, v1.PolicyRules{MaxRuntime: map[string]int{string(v1.CICDScope): 3600}})
	e := testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"tiered", "short"}}, nil)}, tiered, short).For("ws")

	seconds, b := e.MaxRuntime("u", nil, common.PytorchJobKind)
	assert.Equal(t, 21600, seconds)
	assert.Equal(t, "tiered", boundName(b))
	// The shortest entry of the kind's scope.
	seconds, b = e.MaxRuntime("u", nil, common.CICDGithubRunnerKind)
	assert.Equal(t, 3600, seconds)
	assert.Equal(t, "short", boundName(b))
	// A scope without an entry is not limited.
	seconds, b = e.MaxRuntime("u", nil, common.DeploymentKind)
	assert.Zero(t, seconds)
	assert.Nil(t, b)

	v, ok := RuntimeOf(&tiered.Spec.Rules, common.TorchFTKind)
	assert.True(t, ok)
	assert.Equal(t, 21600, v)
	_, ok = RuntimeOf(&tiered.Spec.Rules, common.SandboxKind)
	assert.False(t, ok)
	_, ok = RuntimeOf(&tiered.Spec.Rules, "Unknown")
	assert.False(t, ok)
}

func boundName(b *Bound) string {
	if b == nil {
		return ""
	}
	return b.Name()
}

func TestMaxRuntimeMerge(t *testing.T) {
	ws := []v1.Workspace{*testWorkspace("ws", "c1")}
	policies := []*v1.Policy{
		runtimePolicy("rt-12h", nil, 43200),
		runtimePolicy("rt-3h", nil, 10800),
		runtimePolicy("rt-3d-pt", []string{common.PytorchJobKind}, 259200),
		runtimePolicy("rt-inf", nil, v1.NoLimit),
	}
	e := testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"rt-12h", "rt-3h"}},
		&v1.PolicyBindings{Default: []string{"rt-3d-pt"}})}, policies...).For("ws")

	// The shortest in allOf.
	seconds, b := e.MaxRuntime("u", nil, common.DeploymentKind)
	assert.Equal(t, 10800, seconds)
	assert.Equal(t, "rt-3h", boundName(b))
	// Raised to the longest in oneOf.
	seconds, b = e.MaxRuntime("u", nil, common.PytorchJobKind)
	assert.Equal(t, 259200, seconds)
	assert.Equal(t, "rt-3d-pt", boundName(b))

	// -1 in oneOf lifts the ceiling.
	e = testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"rt-3h"}},
		&v1.PolicyBindings{Default: []string{"rt-inf"}})}, policies...).For("ws")
	seconds, b = e.MaxRuntime("u", nil, common.DeploymentKind)
	assert.Zero(t, seconds)
	assert.Equal(t, "rt-inf", boundName(b))

	// -1 alone in allOf is no ceiling, and oneOf cannot add one.
	e = testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"rt-inf"}},
		&v1.PolicyBindings{Default: []string{"rt-3h"}})}, policies...).For("ws")
	seconds, b = e.MaxRuntime("u", nil, common.DeploymentKind)
	assert.Zero(t, seconds)
	assert.Equal(t, "rt-inf", boundName(b))

	// Nothing in allOf is no ceiling either.
	e = testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetWorkspace, "ws",
		nil, &v1.PolicyBindings{Default: []string{"rt-3h"}})}, policies...).For("ws")
	seconds, b = e.MaxRuntime("u", nil, common.DeploymentKind)
	assert.Zero(t, seconds)
	assert.Nil(t, b)
}

func TestRuntimeCeiling(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"rt-3d-pt"}}, nil)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), cfg,
		runtimePolicy("rt-3d-pt", []string{common.PytorchJobKind}, 259200)).Build()
	ctx := context.Background()

	seconds, b, err := RuntimeCeiling(ctx, c, "u", "ws", common.PytorchJobKind)
	require.NoError(t, err)
	assert.Equal(t, 259200, seconds)
	assert.Equal(t, "rt-3d-pt", boundName(b))
	// Other kinds of the scope have no ceiling.
	seconds, b, err = RuntimeCeiling(ctx, c, "u", "ws", common.TorchFTKind)
	require.NoError(t, err)
	assert.Zero(t, seconds)
	assert.Nil(t, b)

	// A workspace without its own config takes the cluster's.
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"),
		testConfig(v1.PolicyTargetCluster, "c1", &v1.PolicyBindings{Default: []string{"rt-3h"}}, nil),
		runtimePolicy("rt-3h", nil, 10800)).Build()
	seconds, b, err = RuntimeCeiling(ctx, c, "u", "ws", common.DeploymentKind)
	require.NoError(t, err)
	assert.Equal(t, 10800, seconds)
	assert.Equal(t, "rt-3h", boundName(b))
}

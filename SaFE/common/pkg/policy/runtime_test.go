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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

func runtimePolicy(name string, kinds []string, seconds int) *v1.Policy {
	return testPolicy(name, kinds, v1.PolicyRules{MaxRuntime: &seconds})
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

func TestResolveRuntime(t *testing.T) {
	ws := []v1.Workspace{*testWorkspace("ws", "c1")}
	rt := runtimePolicy("rt-3h", nil, 10800)
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"rt-3h"}}, nil)
	e := testIndex(ws, []*v1.PolicyConfig{cfg}, rt).For("ws")

	// Until the config is marked, a Qos value applies.
	seconds, b := ResolveRuntime(e, 43200, "u", common.DeploymentKind)
	assert.Equal(t, 43200, seconds)
	assert.Nil(t, b)
	// An unset Qos value leaves it to the policies.
	seconds, b = ResolveRuntime(e, 0, "u", common.DeploymentKind)
	assert.Equal(t, 10800, seconds)
	assert.Equal(t, "rt-3h", boundName(b))

	// Once marked, the Qos value no longer applies.
	v1.SetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation, "2026-12-28T08:00:00Z")
	e = testIndex(ws, []*v1.PolicyConfig{cfg}, rt).For("ws")
	assert.True(t, RuntimeMigrated(e))
	seconds, b = ResolveRuntime(e, 43200, "u", common.DeploymentKind)
	assert.Equal(t, 10800, seconds)
	assert.Equal(t, "rt-3h", boundName(b))

	// The cluster config is never marked: the Qos value applies while it is set.
	e = testIndex(ws, []*v1.PolicyConfig{testConfig(v1.PolicyTargetCluster, "c1",
		&v1.PolicyBindings{Default: []string{"rt-3h"}}, nil)}, rt).For("ws")
	assert.False(t, RuntimeMigrated(e))
	seconds, _ = ResolveRuntime(e, 43200, "u", common.DeploymentKind)
	assert.Equal(t, 43200, seconds)
}

func TestRuntimeCeiling(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	qos := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws"},
		Spec: v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 43200}}}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"rt-3d-pt"}}, nil)
	v1.SetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation, "2026-12-28T08:00:00Z")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), qos, cfg,
		runtimePolicy("rt-3d-pt", []string{common.PytorchJobKind}, 259200)).Build()
	ctx := context.Background()

	// Off: the Qos value alone.
	seconds, b, err := RuntimeCeiling(ctx, c, "u", "ws", common.PytorchJobKind)
	require.NoError(t, err)
	assert.Equal(t, 43200, seconds)
	assert.Nil(t, b)

	commonconfig.SetValue("workload.policy_max_runtime_enable", "true")
	defer commonconfig.UnsetValue("workload.policy_max_runtime_enable")
	seconds, b, err = RuntimeCeiling(ctx, c, "u", "ws", common.PytorchJobKind)
	require.NoError(t, err)
	assert.Equal(t, 259200, seconds)
	assert.Equal(t, "rt-3d-pt", boundName(b))
	// The migrated config sets nothing for other kinds of the scope.
	seconds, b, err = RuntimeCeiling(ctx, c, "u", "ws", common.TorchFTKind)
	require.NoError(t, err)
	assert.Zero(t, seconds)
	assert.Nil(t, b)
}

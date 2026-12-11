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
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

func capPolicy(name, gpu string) *v1.Policy {
	return testPolicy(name, nil, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: gpu}})
}

func teamCapPolicy(name, gpu string) *v1.Policy {
	return testPolicy(name, nil, v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: gpu}})
}

// quotaConfig is the S5 example: every member 16 GPUs, team-a 64 in total, u1 32 GPUs.
func quotaConfig(target v1.PolicyTargetKind, name string) *v1.PolicyConfig {
	return testConfig(target, name,
		&v1.PolicyBindings{Default: []string{"gpu-16"}, Teams: map[string][]string{"team-a": {"team-gpu-64"}}},
		&v1.PolicyBindings{Users: map[string][]string{"u1": {"gpu-32"}}})
}

func quotaPolicies() []*v1.Policy {
	return []*v1.Policy{capPolicy("gpu-16", "16"), capPolicy("gpu-32", "32"), teamCapPolicy("team-gpu-64", "64")}
}

func TestEffectiveQuota(t *testing.T) {
	ws := []v1.Workspace{*testWorkspace("ws", "c1")}
	e := testIndex(ws, []*v1.PolicyConfig{quotaConfig(v1.PolicyTargetWorkspace, "ws")}, quotaPolicies()...).For("ws")

	q := e.Quota("u1", []string{"team-a"})
	assert.Equal(t, []qos.Limits{{GPU: "16"}}, q.Users)
	assert.Equal(t, []qos.TeamLimit{{Team: "team-a", GPU: "64"}}, q.Teams)
	assert.Equal(t, []qos.Limits{{GPU: "32"}}, q.OneOf)

	q = e.Quota("u2", nil)
	assert.Equal(t, []qos.Limits{{GPU: "16"}}, q.Users)
	assert.Empty(t, q.Teams)
	assert.Empty(t, q.OneOf)

	users, teams, oneOf := e.QuotaBounds("u1", []string{"team-a"})
	assert.Equal(t, "default", users[0].LevelName())
	assert.Equal(t, "team:team-a", teams[0].LevelName())
	assert.Equal(t, "user", oneOf[0].LevelName())
}

func TestQuotaOf(t *testing.T) {
	commonconfig.SetValue("auth.mode", "external")
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	ctx := context.Background()
	member := func(name string) *v1.User {
		u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}}
		v1.SetAnnotation(u, v1.ScimTeamsAnnotation, `["team-a"]`)
		return u
	}
	legacy := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws"},
		Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}}}
	cfg := quotaConfig(v1.PolicyTargetWorkspace, "ws")
	objects := func(extra ...*v1.PolicyConfig) *fake.ClientBuilder {
		b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"), legacy,
			member("u1"), member("u2"))
		for _, p := range quotaPolicies() {
			b = b.WithObjects(p)
		}
		for _, c := range extra {
			b = b.WithObjects(c)
		}
		return b
	}

	// Until the workspace's config is marked for phase b, its Qos decides.
	q, fromPolicies, err := QuotaOf(ctx, objects(cfg.DeepCopy()).Build(), "u1", "ws", true)
	require.NoError(t, err)
	assert.False(t, fromPolicies)
	assert.Equal(t, qos.Quota{Users: []qos.Limits{{GPU: "8"}}}, q)

	marked := cfg.DeepCopy()
	v1.SetAnnotation(marked, v1.PolicyMigratedAtAnnotation, "b:2027-01-18T08:00:00Z")
	q, fromPolicies, err = QuotaOf(ctx, objects(marked).Build(), "u1", "ws", true)
	require.NoError(t, err)
	assert.True(t, fromPolicies)
	assert.Equal(t, []qos.Limits{{GPU: "32"}}, q.OneOf)
	require.Len(t, q.Teams, 1)
	assert.Equal(t, []string{"u1", "u2"}, q.Teams[0].Members)

	// Without members the team total is left as is.
	q, _, err = QuotaOf(ctx, objects(marked).Build(), "u1", "ws", false)
	require.NoError(t, err)
	assert.Nil(t, q.Teams[0].Members)

	// A cluster config marked for phase b does not replace a workspace's Qos.
	clusterCfg := quotaConfig(v1.PolicyTargetCluster, "c1")
	clusterCfg.Spec.AllOf.Teams, clusterCfg.Spec.OneOf = nil, nil
	v1.SetAnnotation(clusterCfg, v1.PolicyMigratedAtAnnotation, "b:2027-01-18T08:00:00Z")
	q, fromPolicies, err = QuotaOf(ctx, objects(clusterCfg).Build(), "u1", "ws", true)
	require.NoError(t, err)
	assert.False(t, fromPolicies)
	assert.Equal(t, qos.Quota{Users: []qos.Limits{{GPU: "8"}}}, q)

	// Without a Qos the policies that apply decide, the cluster's included.
	noQos := fake.NewClientBuilder().WithScheme(scheme).WithObjects(testWorkspace("ws", "c1"),
		member("u1"), clusterCfg, capPolicy("gpu-16", "16")).Build()
	q, fromPolicies, err = QuotaOf(ctx, noQos, "u1", "ws", true)
	require.NoError(t, err)
	assert.True(t, fromPolicies)
	assert.Equal(t, qos.Quota{Users: []qos.Limits{{GPU: "16"}}}, q)
}

func TestUserTeams(t *testing.T) {
	commonconfig.SetValue("auth.mode", "external")
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}}
	v1.SetAnnotation(u, v1.ScimTeamsAnnotation, `["team-a"]`)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(u).Build()

	teams, err := UserTeams(context.Background(), c, "u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a"}, teams)
	teams, err = UserTeams(context.Background(), c, "missing")
	require.NoError(t, err)
	assert.Empty(t, teams)
}

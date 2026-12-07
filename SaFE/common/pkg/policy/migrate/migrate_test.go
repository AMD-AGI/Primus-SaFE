/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

func legacyWorkspace() *v1.Workspace {
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws", UID: "ws-uid"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	ws.Spec.LowUtilization = map[v1.WorkspaceScope]v1.LowUtilizationPolicy{
		v1.TrainScope: {Threshold: 5, Window: "1h", Mode: v1.LowUtilizationAverage, NotifyBefore: "30m"},
		v1.InferScope: {Threshold: 5, Window: "1h", Mode: v1.LowUtilizationAverage, NotifyBefore: "30m"},
	}
	ws.Spec.IdleTime = map[v1.WorkspaceScope]string{v1.SandboxScope: "2h", v1.TrainScope: "1h", v1.InferScope: "3h"}
	return ws
}

// effective resolves a workspace bound to the given policies.
func effective(ws *v1.Workspace, c *v1.WorkloadPolicyConfig, policies []*v1.WorkloadPolicy) *policy.Effective {
	items := make([]v1.WorkloadPolicy, 0, len(policies))
	for _, p := range policies {
		items = append(items, *p)
	}
	return policy.NewIndex([]v1.Workspace{*ws}, []v1.WorkloadPolicyConfig{*c}, items).For(ws.Name)
}

func policyMap(policies []*v1.WorkloadPolicy) map[string]*v1.WorkloadPolicy {
	m := map[string]*v1.WorkloadPolicy{}
	for _, p := range policies {
		m[p.Name] = p
	}
	return m
}

func TestPhaseA(t *testing.T) {
	ws := legacyWorkspace()
	policies, notes := PhaseA(ws)
	require.Len(t, policies, 4)
	// One policy per scope, named by content.
	assert.Equal(t, policy.KindsOfScope(v1.InferScope), policies[0].Spec.WorkloadKinds)
	assert.Equal(t, policy.KindsOfScope(v1.TrainScope), policies[1].Spec.WorkloadKinds)
	assert.Equal(t, []v1.LowUtilizationRule{{Threshold: 5, Window: "1h"}}, policies[1].Spec.Rules.LowUtilization.Rules)
	assert.Zero(t, policies[1].Spec.Rules.LowUtilization.Threshold)
	assert.Equal(t, []string{common.SandboxKind}, policies[2].Spec.WorkloadKinds)
	assert.Equal(t, "2h", policies[2].Spec.Rules.IdleTime)
	assert.True(t, strings.HasPrefix(policies[0].Name, "migrated-lowutilization-"))
	assert.True(t, strings.HasPrefix(policies[2].Name, "migrated-idletime-"))
	// Train's idle time holds for the PyTorchJobs of Agent Sandbox grants.
	assert.Equal(t, []string{common.PytorchJobKind}, policies[3].Spec.WorkloadKinds)
	assert.Equal(t, "1h", policies[3].Spec.Rules.IdleTime)
	assert.Equal(t, []string{"idleTime[Infer]=3h: idle time applies to Sandbox and PyTorchJob only, skipped"}, notes)
	for _, p := range policies {
		assert.Empty(t, policy.ValidatePolicy(p, policy.ValidateOptions{}), p.Name)
	}

	// The same content gets the same name in another workspace.
	other := legacyWorkspace()
	other.Name = "other"
	again, _ := PhaseA(other)
	assert.Equal(t, policies[1].Name, again[1].Name)

	// Behavior is the same before and after: the legacy fields and the migrated config decide alike.
	names := []string{}
	for _, p := range policies {
		names = append(names, p.Name)
	}
	cfg := NewWorkspaceConfig(ws, names)
	assert.Equal(t, "workspace-ws", cfg.Name)
	assert.Equal(t, "ws-uid", string(cfg.OwnerReferences[0].UID))
	assert.Equal(t, "c1", v1.GetLabel(cfg, v1.ClusterIdLabel))
	before := policy.NewIndex([]v1.Workspace{*ws}, nil, nil).For("ws")
	after := effective(ws, cfg, policies)
	for _, kind := range policy.Kinds() {
		b, a := before.LowUtilization("u1", nil, kind), after.LowUtilization("u1", nil, kind)
		assert.Equal(t, b == nil, a == nil, kind)
		if b != nil {
			assert.Equal(t, b.AllOf[0].Policy.Spec.Rules.LowUtilization.EffectiveRules(),
				a.AllOf[0].Policy.Spec.Rules.LowUtilization.EffectiveRules(), kind)
		}
		bi, _ := before.IdleTime("u1", nil, kind)
		ai, _ := after.IdleTime("u1", nil, kind)
		assert.Equal(t, bi, ai, kind)
	}
}

func TestLegacyPhaseA(t *testing.T) {
	ws := legacyWorkspace()
	policies, _ := PhaseA(ws)
	names := []string{}
	for _, p := range policies {
		names = append(names, p.Name)
	}
	cfg := NewWorkspaceConfig(ws, names)
	lowUtil, idle, conflicts := LegacyPhaseA(effective(ws, cfg, policies))
	assert.Empty(t, conflicts)
	assert.Equal(t, map[v1.WorkspaceScope]string{v1.SandboxScope: "2h", v1.TrainScope: "1h"}, idle)
	assert.Len(t, lowUtil, 2)
	assert.Equal(t, []v1.LowUtilizationRule{{Threshold: 5, Window: "1h"}}, lowUtil[v1.TrainScope].Rules)

	// A policy that checks only some kinds of a scope cannot be written back.
	partial := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "pt"}, Spec: v1.WorkloadPolicySpec{
		WorkloadKinds: []string{common.PytorchJobKind},
		Rules:         v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Mode: v1.LowUtilizationAverage, Rules: []v1.LowUtilizationRule{{Threshold: 9, Window: "2h"}}}},
	}}
	AttachDefault(cfg, "pt")
	lowUtil, _, conflicts = LegacyPhaseA(effective(ws, cfg, append(policies, partial)))
	assert.Equal(t, []string{"lowUtilization[Train]"}, conflicts)
	_, ok := lowUtil[v1.TrainScope]
	assert.False(t, ok)
	assert.Contains(t, lowUtil, v1.InferScope)
}

func TestSetScope(t *testing.T) {
	ws := legacyWorkspace()
	policies, _ := PhaseA(ws)
	names := []string{}
	for _, p := range policies {
		names = append(names, p.Name)
	}
	cfg := NewWorkspaceConfig(ws, names)
	trainPolicy := policies[1].Name

	value := &v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{Threshold: 8, Window: "2h", Mode: v1.LowUtilizationMin}}
	change, err := SetScope(cfg, policyMap(policies), "ws", policy.RuleLowUtilization, v1.TrainScope, value)
	require.NoError(t, err)
	assert.Equal(t, []string{trainPolicy}, change.Unbound)
	assert.Equal(t, "ws-lowutilization-train", change.Upsert.Name)
	assert.Equal(t, policy.KindsOfScope(v1.TrainScope), change.Upsert.Spec.WorkloadKinds)
	assert.Equal(t, []v1.LowUtilizationRule{{Threshold: 8, Window: "2h"}}, change.Upsert.Spec.Rules.LowUtilization.Rules)
	assert.Contains(t, cfg.Spec.AllOf.Default, "ws-lowutilization-train")
	assert.NotContains(t, cfg.Spec.AllOf.Default, trainPolicy)

	// Setting it again replaces the scope's own policy in place.
	all := append(policies, change.Upsert)
	change, err = SetScope(cfg, policyMap(all), "ws", policy.RuleLowUtilization, v1.TrainScope, value)
	require.NoError(t, err)
	assert.Empty(t, change.Unbound)

	// Removing it unbinds the scope's policy.
	change, err = SetScope(cfg, policyMap(all), "ws", policy.RuleLowUtilization, v1.TrainScope, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"ws-lowutilization-train"}, change.Unbound)
	assert.Nil(t, change.Upsert)

	// A policy covering more than the scope cannot be expressed per scope.
	wide := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "wide"},
		Spec: v1.WorkloadPolicySpec{Rules: v1.PolicyRules{LowUtilization: value.LowUtilization}}}
	AttachDefault(cfg, "wide")
	_, err = SetScope(cfg, policyMap(append(all, wide)), "ws", policy.RuleLowUtilization, v1.TrainScope, value)
	assert.ErrorContains(t, err, "WorkloadPolicy wide in allOf also sets lowUtilization for scope Train")

	_, err = SetScope(cfg, policyMap(all), "ws", policy.RuleIdleTime, v1.InferScope, &v1.PolicyRules{IdleTime: "1h"})
	assert.ErrorContains(t, err, "idleTime does not apply to scope Infer")

	// Train's idle time is held for PyTorchJobs only.
	change, err = SetScope(cfg, policyMap(all), "ws", policy.RuleIdleTime, v1.TrainScope, &v1.PolicyRules{IdleTime: "1h"})
	require.NoError(t, err)
	assert.Equal(t, []string{common.PytorchJobKind}, change.Upsert.Spec.WorkloadKinds)
}

func TestMarkMigrated(t *testing.T) {
	cfg := NewWorkspaceConfig(legacyWorkspace(), nil)
	MarkMigrated(cfg, v1.WorkloadPolicyMigratedPhaseA, time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC))
	assert.Equal(t, "a:2026-12-15T08:00:00Z", v1.GetAnnotation(cfg, v1.WorkloadPolicyMigratedAtAnnotation))
	assert.Equal(t, v1.WorkloadPolicyMigratedPhaseA, cfg.MigratedPhase())
	assert.Nil(t, cfg.Spec.AllOf)
}

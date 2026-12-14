/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func tierPolicy(name, tier string, personal bool, rules v1.PolicyRules) *v1.Policy {
	p := testPolicy(name, nil, rules)
	p.Spec.Tier = &v1.PolicyTier{Name: tier, Personal: personal}
	return p
}

func privilegePolicy(name string, rules v1.PolicyRules) *v1.Policy {
	p := testPolicy(name, nil, rules)
	p.Spec.Privilege = &v1.PolicyPrivilege{Name: "Long runtime 7d"}
	return p
}

// A tier sets only the rules of one person, a privilege only what it may relax, and not both kinds at once.
func TestValidateKindSpec(t *testing.T) {
	week, nodes := 604800, 2
	opts := ValidateOptions{MaxRuntime: true}
	assert.Empty(t, ValidatePolicy(tierPolicy("basic", "Basic", false, v1.PolicyRules{MaxRuntime: &week}), opts))
	assert.Empty(t, ValidatePolicy(tierPolicy("ws-alice", "", true, v1.PolicyRules{MaxRuntime: &week}), opts))
	assert.Empty(t, ValidatePolicy(privilegePolicy("long", v1.PolicyRules{MaxRuntime: &week}), opts))

	cases := []struct {
		name   string
		policy *v1.Policy
		want   string
	}{
		{"tier without name", tierPolicy("t", "", false, v1.PolicyRules{IdleTime: "1h"}), "spec.tier.name: required"},
		{"tier name with space", tierPolicy("t", "Advanced 1", false, v1.PolicyRules{IdleTime: "1h"}), "spec.tier.name:"},
		{"tier with node cap", tierPolicy("t", "T", false, v1.PolicyRules{WorkloadMaxNodes: &nodes}),
			"spec.rules.workloadMaxNodes: a tier may only set the rules of one person"},
		{"privilege with node cap", privilegePolicy("p", v1.PolicyRules{WorkloadMaxNodes: &nodes}),
			"spec.rules.workloadMaxNodes: a privilege may only set"},
		{"both kinds", func() *v1.Policy {
			p := tierPolicy("t", "T", false, v1.PolicyRules{IdleTime: "1h"})
			p.Spec.Privilege = &v1.PolicyPrivilege{Name: "x"}
			return p
		}(), "spec: tier and privilege are mutually exclusive"},
	}
	for _, c := range cases {
		assert.Contains(t, errorText(ValidatePolicy(c.policy, opts)), c.want, c.name)
	}
	// A privilege never carries a resource ceiling, whatever the phase.
	p := privilegePolicy("p", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}})
	assert.Contains(t, errorText(ValidatePolicy(p, ValidateOptions{PhaseB: true})), "spec.rules.maxResources: a privilege may only set")
}

// A shared tier is bound at allOf.default, allOf.teams or oneOf.users, at most one per position; a
// personal policy and a privilege only at oneOf.users.
func TestValidateKindPlacement(t *testing.T) {
	basic := tierPolicy("basic", "Basic", false, v1.PolicyRules{IdleTime: "1h"})
	adv := tierPolicy("adv", "Advanced", false, v1.PolicyRules{IdleTime: "2h"})
	own := tierPolicy("ws-alice", "Basic", true, v1.PolicyRules{IdleTime: "3h"})
	priv := privilegePolicy("no-idle", v1.PolicyRules{IdleTime: v1.NoLimitStr})
	plain := testPolicy("plain", nil, v1.PolicyRules{IdleTime: "4h"})
	lookup := func(name string) *v1.Policy {
		return map[string]*v1.Policy{"basic": basic, "adv": adv, "ws-alice": own, "no-idle": priv, "plain": plain}[name]
	}
	opts := ValidateOptions{PhaseB: true}

	ok := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{
		Default: []string{"basic", "plain"},
	}, &v1.PolicyBindings{Users: map[string][]string{"alice": {"ws-alice", "no-idle"}, "bob": {"adv"}, "erin": {"no-idle"}}})
	assert.Empty(t, ValidateConfig(ok, lookup, opts))

	for name, c := range map[string]struct {
		allOf, oneOf *v1.PolicyBindings
		want         string
	}{
		"two tiers at default":     {&v1.PolicyBindings{Default: []string{"basic", "adv"}}, nil, "spec.allOf.default: binds more than one tier (basic, adv)"},
		"tier at oneOf.default":    {nil, &v1.PolicyBindings{Default: []string{"basic"}}, "Policy basic is a tier, which may only be bound at"},
		"tier at allOf.users":      {&v1.PolicyBindings{Users: map[string][]string{"bob": {"adv"}}}, nil, "Policy adv is a tier, which may only be bound at"},
		"personal at default":      {&v1.PolicyBindings{Default: []string{"ws-alice"}}, nil, "Policy ws-alice is a personal policy"},
		"personal in allOf.users":  {&v1.PolicyBindings{Users: map[string][]string{"alice": {"ws-alice"}}}, nil, "Policy ws-alice is a personal policy"},
		"two tiers at oneOf.users": {nil, &v1.PolicyBindings{Users: map[string][]string{"alice": {"ws-alice", "adv"}}}, "spec.oneOf.users[alice]: binds more than one tier"},
		"privilege in allOf":       {&v1.PolicyBindings{Users: map[string][]string{"erin": {"no-idle"}}}, nil, "Policy no-idle is a privilege"},
		"privilege at oneOf.teams": {nil, &v1.PolicyBindings{Teams: map[string][]string{"t": {"no-idle"}}}, "Policy no-idle is a privilege"},
	} {
		cfg := testConfig(v1.PolicyTargetWorkspace, "ws", c.allOf, c.oneOf)
		assert.Contains(t, errorText(ValidateConfig(cfg, lookup, opts)), c.want, name)
	}
	assert.Contains(t, errorText(TierPositionErrors(testConfig(v1.PolicyTargetWorkspace, "ws",
		nil, &v1.PolicyBindings{Users: map[string][]string{"bob": {"adv", "basic"}}}), lookup)),
		"spec.oneOf.users[bob]: binds more than one tier")
	// Personal policies may override the tier they are based on.
	assert.Empty(t, TierPositionErrors(testConfig(v1.PolicyTargetWorkspace, "ws",
		nil, &v1.PolicyBindings{Users: map[string][]string{"alice": {"basic", "ws-alice"}}}), lookup))
}

// The type label follows the spec; tier names clash within the same cluster or with a tier of every cluster,
// unless the policies are components of one tier that set different rules or kinds.
func TestPolicyTypeAndLabels(t *testing.T) {
	basic := tierPolicy("basic", "Basic", false, v1.PolicyRules{IdleTime: "1h"})
	assert.Equal(t, v1.PolicyTypeTier, PolicyType(basic, ""))
	assert.Equal(t, v1.PolicyTypeWorkspaceDefault, PolicyType(basic, v1.PolicyTypeWorkspaceDefault))
	assert.Equal(t, v1.PolicyTypePersonal, PolicyType(tierPolicy("x", "", true, v1.PolicyRules{}), v1.PolicyTypeTier))
	assert.Equal(t, v1.PolicyTypePrivilege, PolicyType(privilegePolicy("p", v1.PolicyRules{}), ""))
	plain := testPolicy("plain", nil, v1.PolicyRules{IdleTime: "1h"})
	assert.Equal(t, "", PolicyType(plain, v1.PolicyTypeTier))
	assert.Equal(t, v1.PolicyTypeMigrated, PolicyType(plain, v1.PolicyTypeMigrated))

	basic.Labels = map[string]string{v1.PolicyTypeLabel: v1.PolicyTypePrivilege, v1.PolicyTierNameLabel: "Other"}
	assert.Len(t, LabelErrors(basic), 2)
	basic.Labels = map[string]string{v1.PolicyTypeLabel: v1.PolicyTypeTier, v1.PolicyTierNameLabel: "Basic"}
	assert.Empty(t, LabelErrors(basic))
	plain.Labels = map[string]string{v1.PolicyPrivilegeGrantableLabel: v1.PolicyGrantableWorkspaceAdmin}
	assert.Len(t, LabelErrors(plain), 1)

	other := tierPolicy("basic-2", "Basic", false, v1.PolicyRules{IdleTime: "1h"})
	assert.True(t, TierNameClash(basic, other))
	basic.Labels[v1.PolicyTierClusterLabel] = "c1"
	other.Labels = map[string]string{v1.PolicyTierClusterLabel: "c2"}
	assert.False(t, TierNameClash(basic, other))
	other.Labels[v1.PolicyTierClusterLabel] = "c1"
	assert.True(t, TierNameClash(basic, other))
	assert.False(t, TierNameClash(basic, tierPolicy("ws-alice", "Basic", true, v1.PolicyRules{})))
	runtime := 3600
	assert.False(t, TierNameClash(basic, tierPolicy("basic-rt", "Basic", false, v1.PolicyRules{MaxRuntime: &runtime})))
	sandbox := tierPolicy("basic-idle", "Basic", false, v1.PolicyRules{IdleTime: "2h"})
	sandbox.Spec.WorkloadKinds = []string{common.SandboxKind}
	assert.True(t, TierNameClash(basic, sandbox))
	basic.Spec.WorkloadKinds = []string{common.PytorchJobKind}
	assert.False(t, TierNameClash(basic, sandbox))
}

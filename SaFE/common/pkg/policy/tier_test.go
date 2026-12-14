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

func tierPolicy(name string, rules v1.PolicyRules) *v1.Policy {
	p := testPolicy(name, nil, rules)
	v1.SetLabel(p, v1.PolicyTierLabel, v1.TrueStr)
	return p
}

func personalTestPolicy(workspace, user string, rules v1.PolicyRules) *v1.Policy {
	p := testPolicy(workspace+"-"+user, nil, rules)
	v1.SetLabel(p, v1.PolicyWorkspaceLabel, workspace)
	v1.SetLabel(p, v1.PolicyUserLabel, user)
	return p
}

// A tier and a personal policy set only the rules of one person, for every workload kind, and a
// policy is not both.
func TestValidateKindSpec(t *testing.T) {
	week, nodes := runtimeMap(nil, 604800), 2
	opts := ValidateOptions{MaxRuntime: true}
	assert.Empty(t, ValidatePolicy(tierPolicy("basic", v1.PolicyRules{MaxRuntime: week, IdleTime: "1h"}), opts))
	assert.Empty(t, ValidatePolicy(personalTestPolicy("ws", "alice", v1.PolicyRules{MaxRuntime: week,
		LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}}), opts))

	cases := []struct {
		name   string
		policy *v1.Policy
		want   string
	}{
		{"tier with node cap", tierPolicy("t", v1.PolicyRules{WorkloadMaxNodes: &nodes}),
			"spec.rules.workloadMaxNodes: a tier may only set the rules of one person"},
		{"personal with node cap", personalTestPolicy("ws", "alice", v1.PolicyRules{WorkloadMaxNodes: &nodes}),
			"spec.rules.workloadMaxNodes: a personal policy may only set"},
		{"both kinds", func() *v1.Policy {
			p := personalTestPolicy("ws", "alice", v1.PolicyRules{IdleTime: "1h"})
			v1.SetLabel(p, v1.PolicyTierLabel, v1.TrueStr)
			return p
		}(), "metadata.labels: a policy is either a tier or the personal policy of a user, not both"},
		{"tier with kinds", func() *v1.Policy {
			p := tierPolicy("t", v1.PolicyRules{MaxRuntime: runtimeMap([]string{common.PytorchJobKind}, 3600)})
			p.Spec.WorkloadKinds = []string{common.PytorchJobKind}
			return p
		}(), "spec.workloadKinds: a tier applies to every workload kind"},
	}
	for _, c := range cases {
		assert.Contains(t, errorText(ValidatePolicy(c.policy, opts)), c.want, c.name)
	}
}

// A tier is bound in allOf, at most one per position; a personal policy only at oneOf.users of its
// user in the config of its workspace.
func TestValidateKindPlacement(t *testing.T) {
	basic := tierPolicy("basic", v1.PolicyRules{IdleTime: "1h"})
	adv := tierPolicy("adv", v1.PolicyRules{IdleTime: "2h"})
	own := personalTestPolicy("ws", "alice", v1.PolicyRules{IdleTime: "3h"})
	other := personalTestPolicy("ws", "alice2", v1.PolicyRules{IdleTime: "3h"})
	plain := testPolicy("plain", nil, v1.PolicyRules{IdleTime: "4h"})
	lookup := func(name string) *v1.Policy {
		return map[string]*v1.Policy{"basic": basic, "adv": adv, own.Name: own, other.Name: other, "plain": plain}[name]
	}
	opts := ValidateOptions{PhaseB: true}

	ok := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{
		Default: []string{"basic", "plain"},
		Teams:   map[string][]string{"t": {"adv"}},
		Users:   map[string][]string{"bob": {"adv"}, "alice": {"adv"}},
	}, &v1.PolicyBindings{Users: map[string][]string{"alice": {own.Name, "plain"}}})
	assert.Empty(t, ValidateConfig(ok, lookup, opts))

	for name, c := range map[string]struct {
		target       string
		allOf, oneOf *v1.PolicyBindings
		want         string
	}{
		"two tiers at default": {"ws", &v1.PolicyBindings{Default: []string{"basic", "adv"}}, nil,
			"spec.allOf.default: binds more than one tier (basic, adv)"},
		"two tiers at a user": {"ws", &v1.PolicyBindings{Users: map[string][]string{"bob": {"adv", "basic"}}}, nil,
			"spec.allOf.users[bob]: binds more than one tier"},
		"tier at oneOf.users": {"ws", nil, &v1.PolicyBindings{Users: map[string][]string{"bob": {"adv"}}},
			"Policy adv is a tier, which may only be bound in allOf"},
		"tier at oneOf.default": {"ws", nil, &v1.PolicyBindings{Default: []string{"basic"}},
			"Policy basic is a tier, which may only be bound in allOf"},
		"personal at default": {"ws", &v1.PolicyBindings{Default: []string{own.Name}}, nil,
			"Policy ws-alice is the personal policy of alice in workspace ws"},
		"personal in allOf.users": {"ws", &v1.PolicyBindings{Users: map[string][]string{"alice": {own.Name}}}, nil,
			"Policy ws-alice is the personal policy"},
		"personal of another user": {"ws", nil, &v1.PolicyBindings{Users: map[string][]string{"bob": {own.Name}}},
			"Policy ws-alice is the personal policy"},
		"personal in another workspace": {"ws2", nil, &v1.PolicyBindings{Users: map[string][]string{"alice": {own.Name}}},
			"Policy ws-alice is the personal policy"},
		"two personal policies": {"ws", nil, &v1.PolicyBindings{Users: map[string][]string{"alice": {own.Name, other.Name}}},
			"spec.oneOf.users[alice]: binds more than one personal policy"},
	} {
		cfg := testConfig(v1.PolicyTargetWorkspace, c.target, c.allOf, c.oneOf)
		assert.Contains(t, errorText(ValidateConfig(cfg, lookup, opts)), c.want, name)
	}
	assert.Contains(t, errorText(PositionErrors(testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Users: map[string][]string{"bob": {"adv", "basic"}}}, nil), lookup)),
		"spec.allOf.users[bob]: binds more than one tier")
	assert.Empty(t, PositionErrors(ok, lookup))
}

// The tier label is "true"; the tier order and cluster only mark a tier; the user label needs the
// workspace label. A tier is offered in its cluster.
func TestTierLabels(t *testing.T) {
	basic := tierPolicy("basic", v1.PolicyRules{IdleTime: "1h"})
	assert.Empty(t, LabelErrors(basic))
	basic.Labels[v1.PolicyTierLabel] = "yes"
	assert.Len(t, LabelErrors(basic), 1)
	assert.False(t, basic.IsTier())
	basic.Labels[v1.PolicyTierLabel] = v1.TrueStr

	plain := testPolicy("plain", nil, v1.PolicyRules{IdleTime: "1h"})
	plain.Labels = map[string]string{v1.PolicyTierOrderLabel: "1", v1.PolicyTierClusterLabel: "c1"}
	assert.Len(t, LabelErrors(plain), 2)
	plain.Labels = map[string]string{v1.PolicyUserLabel: "alice"}
	assert.Len(t, LabelErrors(plain), 1)
	assert.False(t, plain.IsPersonal())
	plain.Labels = map[string]string{v1.PolicyWorkspaceLabel: "ws"}
	assert.Empty(t, LabelErrors(plain))
	assert.False(t, plain.IsPersonal())

	c1, c2 := testWorkspace("ws", "c1"), testWorkspace("ws2", "c2")
	assert.True(t, TierOfferedIn(basic, c1))
	basic.Labels[v1.PolicyTierClusterLabel] = "c1"
	assert.True(t, TierOfferedIn(basic, c1))
	assert.False(t, TierOfferedIn(basic, c2))
	assert.False(t, TierOfferedIn(personalTestPolicy("ws", "alice", v1.PolicyRules{}), c1))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"slices"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const (
	RuleLowUtilization   = "lowUtilization"
	RuleIdleTime         = "idleTime"
	RuleMaxRuntime       = "maxRuntime"
	RuleWorkloadMaxNodes = "workloadMaxNodes"
	RuleMaxResources     = "maxResources"
	RuleTeamMaxResources = "teamMaxResources"
)

// Level names where in a config a policy is bound.
type Level string

const (
	LevelDefault Level = "default"
	LevelTeam    Level = "team"
	LevelUser    Level = "user"
)

// Set names which list of a config a policy is bound in.
type Set string

const (
	SetAllOf Set = "allOf"
	SetOneOf Set = "oneOf"
)

// Rule describes one field of v1.PolicyRules. Validation, matching and the effective policy
// query read this table, so a new rule is a new field plus one entry here.
type Rule struct {
	Name string
	// The migration phase that moves the rule out of the legacy fields. Rules of phase b are
	// rejected until phase b is enabled.
	Phase string
	// The workload kinds the rule applies to. Empty means every kind.
	Kinds []string
	// Whether a policy setting the rule must apply to every kind.
	AllKinds bool
	// The levels a policy setting the rule may be bound at.
	Levels []Level
	// Whether a policy setting the rule may be bound in oneOf.
	InOneOf bool
	// Reports whether the rule is set in a rule set.
	IsSet func(r *v1.PolicyRules) bool
	// Reports whether the rule is set for a workload kind, when only some entries of the rule
	// apply to it. nil means IsSet.
	IsSetForKind func(r *v1.PolicyRules, kind string) bool
}

// SetFor reports whether the rule is set in a rule set for a workload kind; "" asks for any kind.
func (r *Rule) SetFor(rules *v1.PolicyRules, kind string) bool {
	if kind == "" || r.IsSetForKind == nil {
		return r.IsSet(rules)
	}
	return r.IsSetForKind(rules, kind)
}

// AppliesTo reports whether the rule applies to the workload kind.
func (r *Rule) AppliesTo(kind string) bool {
	return len(r.Kinds) == 0 || slices.Contains(r.Kinds, kind)
}

// Allows reports whether a policy setting the rule may be bound at a level of a set.
func (r *Rule) Allows(set Set, level Level) bool {
	return slices.Contains(r.Levels, level) && (set == SetAllOf || r.InOneOf)
}

var rules = []Rule{
	{
		Name:    RuleLowUtilization,
		Phase:   v1.PolicyMigratedPhaseA,
		Levels:  []Level{LevelDefault, LevelTeam, LevelUser},
		InOneOf: true,
		IsSet:   func(r *v1.PolicyRules) bool { return r.LowUtilization != nil },
	},
	{
		Name:  RuleIdleTime,
		Phase: v1.PolicyMigratedPhaseA,
		// The dispatcher reads it for Sandboxes and for the PyTorchJobs of Agent Sandbox grants.
		Kinds:   []string{common.SandboxKind, common.PytorchJobKind},
		Levels:  []Level{LevelDefault, LevelTeam, LevelUser},
		InOneOf: true,
		IsSet:   func(r *v1.PolicyRules) bool { return r.IdleTime != "" },
	},
	{
		Name: RuleMaxRuntime,
		// Accepted once workload.policy_max_runtime_enable is on, see ValidateOptions.
		Phase:   v1.PolicyMigratedPhaseA,
		Levels:  []Level{LevelDefault, LevelTeam, LevelUser},
		InOneOf: true,
		IsSet:   func(r *v1.PolicyRules) bool { return len(r.MaxRuntime) > 0 },
		IsSetForKind: func(r *v1.PolicyRules, kind string) bool {
			_, ok := RuntimeOf(r, kind)
			return ok
		},
	},
	{
		// No legacy field holds it. It mirrors a node limit of the scheduler behind the workspace,
		// which binds every member alike, so only allOf.default.
		Name:   RuleWorkloadMaxNodes,
		Phase:  v1.PolicyMigratedPhaseA,
		Levels: []Level{LevelDefault},
		IsSet:  func(r *v1.PolicyRules) bool { return r.WorkloadMaxNodes != nil },
	},
	{
		Name:     RuleMaxResources,
		Phase:    v1.PolicyMigratedPhaseB,
		AllKinds: true,
		Levels:   []Level{LevelDefault, LevelTeam, LevelUser},
		InOneOf:  true,
		IsSet:    func(r *v1.PolicyRules) bool { return r.MaxResources != nil },
	},
	{
		Name:     RuleTeamMaxResources,
		Phase:    v1.PolicyMigratedPhaseB,
		AllKinds: true,
		Levels:   []Level{LevelTeam},
		IsSet:    func(r *v1.PolicyRules) bool { return r.TeamMaxResources != nil },
	},
}

// Rules returns the rule table.
func Rules() []Rule {
	return rules
}

// RuleOf returns the named rule, or nil.
func RuleOf(name string) *Rule {
	for i := range rules {
		if rules[i].Name == name {
			return &rules[i]
		}
	}
	return nil
}

// SetRules returns the rules set in a rule set.
func SetRules(r *v1.PolicyRules) []*Rule {
	if r == nil {
		return nil
	}
	var set []*Rule
	for i := range rules {
		if rules[i].IsSet(r) {
			set = append(set, &rules[i])
		}
	}
	return set
}

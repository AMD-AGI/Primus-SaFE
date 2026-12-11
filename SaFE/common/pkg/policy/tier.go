/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

var (
	// tierRules are the rules of one person, the only ones a tier may set.
	tierRules = []string{RuleMaxResources, RuleMaxRuntime, RuleLowUtilization, RuleIdleTime}
	// privilegeRules are the rules a privilege may relax. A resource ceiling in oneOf would let its
	// holder pass every allOf ceiling of the rule, team totals included.
	privilegeRules = []string{RuleLowUtilization, RuleIdleTime, RuleMaxRuntime}
)

// validateKindSpec checks spec.tier and spec.privilege of a policy.
func validateKindSpec(p *v1.Policy) []error {
	var errs []error
	spec := &p.Spec
	if spec.Tier != nil && spec.Privilege != nil {
		errs = append(errs, fmt.Errorf("spec: tier and privilege are mutually exclusive"))
	}
	if t := spec.Tier; t != nil {
		switch {
		case t.Name == "" && !t.Personal:
			errs = append(errs, fmt.Errorf("spec.tier.name: required"))
		case t.Name != "":
			if msgs := validation.IsValidLabelValue(t.Name); len(msgs) > 0 {
				errs = append(errs, fmt.Errorf("spec.tier.name: %s", strings.Join(msgs, "; ")))
			}
		}
		for _, rule := range SetRules(&spec.Rules) {
			if !slices.Contains(tierRules, rule.Name) {
				errs = append(errs, fmt.Errorf("spec.rules.%s: a tier may only set the rules of one person: [%s]",
					rule.Name, strings.Join(tierRules, ", ")))
			}
		}
	}
	if pr := spec.Privilege; pr != nil {
		if strings.TrimSpace(pr.Name) == "" {
			errs = append(errs, fmt.Errorf("spec.privilege.name: required"))
		} else if len(pr.Name) > validation.LabelValueMaxLength {
			errs = append(errs, fmt.Errorf("spec.privilege.name: at most %d characters", validation.LabelValueMaxLength))
		}
		for _, rule := range SetRules(&spec.Rules) {
			if !slices.Contains(privilegeRules, rule.Name) {
				errs = append(errs, fmt.Errorf("spec.rules.%s: a privilege may only set [%s]",
					rule.Name, strings.Join(privilegeRules, ", ")))
			}
		}
	}
	return errs
}

// kindPlacementErrors reports a tier or privilege bound where its kind may not be: a tier only in
// allOf, a personal policy only at allOf.users, a privilege only at oneOf.users.
func kindPlacementErrors(path string, p *v1.Policy, set Set, level Level) []error {
	switch {
	case p.IsPersonal() && (set != SetAllOf || level != LevelUser):
		return []error{fmt.Errorf("%s: Policy %s is a personal policy, which may only be bound at %s.users",
			path, p.Name, SetAllOf)}
	case p.IsTier() && set != SetAllOf:
		return []error{fmt.Errorf("%s: Policy %s is a tier, which may only be bound in %s", path, p.Name, SetAllOf)}
	case p.IsPrivilege() && (set != SetOneOf || level != LevelUser):
		return []error{fmt.Errorf("%s: Policy %s is a privilege, which may only be bound at %s.users",
			path, p.Name, SetOneOf)}
	}
	return nil
}

// tierCountError reports a list of allOf that binds more than one tier: a position takes at most one.
func tierCountError(prefix string, tiers []string) error {
	return fmt.Errorf("%s: binds more than one tier (%s); a position takes at most one",
		prefix, strings.Join(tiers, ", "))
}

// tierCountErrors checks one list of allOf with tierCountError.
func tierCountErrors(prefix string, names []string, lookup func(string) *v1.Policy) []error {
	var tiers []string
	for _, name := range names {
		if p := lookup(name); p.IsTier() && !slices.Contains(tiers, name) {
			tiers = append(tiers, name)
		}
	}
	if len(tiers) <= 1 {
		return nil
	}
	return []error{tierCountError(prefix, tiers)}
}

// TierPositionErrors checks that no position of the config's allOf binds more than one tier.
func TierPositionErrors(c *v1.PolicyConfig, lookup func(string) *v1.Policy) []error {
	b := c.Spec.AllOf
	if b == nil {
		return nil
	}
	prefix := "spec." + string(SetAllOf)
	errs := tierCountErrors(prefix+".default", b.Default, lookup)
	for _, key := range sortedKeys(b.Teams) {
		errs = append(errs, tierCountErrors(fmt.Sprintf("%s.teams[%s]", prefix, key), b.Teams[key], lookup)...)
	}
	for _, key := range sortedKeys(b.Users) {
		errs = append(errs, tierCountErrors(fmt.Sprintf("%s.users[%s]", prefix, key), b.Users[key], lookup)...)
	}
	return errs
}

// PolicyType returns the value of v1.PolicyTypeLabel that matches the spec of a policy. current is
// the label it has now: a shared tier keeps workspace-default, a policy of no kind keeps migrated.
func PolicyType(p *v1.Policy, current string) string {
	switch {
	case p.IsPrivilege():
		return v1.PolicyTypePrivilege
	case p.IsPersonal():
		return v1.PolicyTypePersonal
	case p.IsTier():
		if current == v1.PolicyTypeWorkspaceDefault {
			return current
		}
		return v1.PolicyTypeTier
	case current == v1.PolicyTypeMigrated:
		return current
	}
	return ""
}

// LabelErrors reports the labels of a policy that contradict its spec.
func LabelErrors(p *v1.Policy) []error {
	var errs []error
	labels := p.GetLabels()
	if current, ok := labels[v1.PolicyTypeLabel]; ok && current != PolicyType(p, current) {
		errs = append(errs, fmt.Errorf("metadata.labels[%s]: %q does not match the spec", v1.PolicyTypeLabel, current))
	}
	if name, ok := labels[v1.PolicyTierNameLabel]; ok && (!p.IsTier() || p.Spec.Tier.Name != name) {
		errs = append(errs, fmt.Errorf("metadata.labels[%s]: %q does not match spec.tier.name", v1.PolicyTierNameLabel, name))
	}
	if v, ok := labels[v1.PolicyPrivilegeGrantableLabel]; ok && (!p.IsPrivilege() || v != v1.PolicyGrantableWorkspaceAdmin) {
		errs = append(errs, fmt.Errorf("metadata.labels[%s]: only %q on a privilege",
			v1.PolicyPrivilegeGrantableLabel, v1.PolicyGrantableWorkspaceAdmin))
	}
	return errs
}

// TierCluster returns the cluster a shared tier is offered in, "" for every cluster.
func TierCluster(p *v1.Policy) string {
	return p.GetLabels()[v1.PolicyTierClusterLabel]
}

// TierNameClash reports whether two shared tiers have the same name in overlapping clusters.
func TierNameClash(a, b *v1.Policy) bool {
	if !a.IsSharedTier() || !b.IsSharedTier() || a.Name == b.Name || a.Spec.Tier.Name != b.Spec.Tier.Name {
		return false
	}
	ca, cb := TierCluster(a), TierCluster(b)
	return ca == "" || cb == "" || ca == cb
}

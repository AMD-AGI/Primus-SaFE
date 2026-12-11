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
	// privilegeRules are the rules a privilege may relax. The resource ceiling of a person comes
	// from the tier bound to the person, so a privilege never carries one.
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

// kindPlacementErrors reports a tier or privilege bound where its kind may not be: a shared tier at
// allOf.default, allOf.teams or oneOf.users; a personal policy and a privilege only at oneOf.users.
func kindPlacementErrors(path string, p *v1.Policy, set Set, level Level) []error {
	personalPosition := set == SetOneOf && level == LevelUser
	switch {
	case p.IsPersonal() && !personalPosition:
		return []error{fmt.Errorf("%s: Policy %s is a personal policy, which may only be bound at %s.users",
			path, p.Name, SetOneOf)}
	case p.IsTier() && !personalPosition && (set != SetAllOf || level == LevelUser):
		return []error{fmt.Errorf("%s: Policy %s is a tier, which may only be bound at %s.default, %s.teams or %s.users",
			path, p.Name, SetAllOf, SetAllOf, SetOneOf)}
	case p.IsPrivilege() && (set != SetOneOf || level != LevelUser):
		return []error{fmt.Errorf("%s: Policy %s is a privilege, which may only be bound at %s.users",
			path, p.Name, SetOneOf)}
	}
	return nil
}

// tierPositionError reports a position whose tier policies are not one tier: a position takes the
// policies of at most one tier, and two of them may not set the same rule for the same kind. A tier
// may thus be split by kind, e.g. a timeout ceiling for some kinds next to a resource ceiling. At
// oneOf.users the user's personal policies may sit next to the tier they are based on; what they
// set overrides the tier, see RuleBounds.
func tierPositionError(prefix string, tiers []*v1.Policy) error {
	if len(tiers) <= 1 {
		return nil
	}
	var names []string
	for _, p := range tiers {
		names = append(names, p.Name)
	}
	first := tiers[0].Spec.Tier
	for _, p := range tiers[1:] {
		if p.Spec.Tier.Name != first.Name {
			return fmt.Errorf("%s: binds more than one tier (%s); a position takes at most one",
				prefix, strings.Join(names, ", "))
		}
	}
	for i := range tiers {
		for j := i + 1; j < len(tiers); j++ {
			if tiers[i].IsPersonal() != tiers[j].IsPersonal() {
				continue
			}
			if rule := overlappingRule(tiers[i], tiers[j]); rule != "" {
				return fmt.Errorf("%s: %s and %s of the same tier both set %s for a workload kind",
					prefix, tiers[i].Name, tiers[j].Name, rule)
			}
		}
	}
	return nil
}

func overlappingRule(a, b *v1.Policy) string {
	for _, rule := range SetRules(&a.Spec.Rules) {
		if !rule.IsSet(&b.Spec.Rules) {
			continue
		}
		for _, kind := range Kinds() {
			if rule.AppliesTo(kind) && AppliesToKind(a, kind) && AppliesToKind(b, kind) {
				return rule.Name
			}
		}
	}
	return ""
}

// tierCountErrors checks one position with tierPositionError.
func tierCountErrors(prefix string, names []string, lookup func(string) *v1.Policy) []error {
	var tiers []*v1.Policy
	seen := map[string]bool{}
	for _, name := range names {
		if p := lookup(name); p.IsTier() && !seen[name] {
			seen[name] = true
			tiers = append(tiers, p)
		}
	}
	if err := tierPositionError(prefix, tiers); err != nil {
		return []error{err}
	}
	return nil
}

// TierPositionErrors checks that no position of the config binds more than one tier.
func TierPositionErrors(c *v1.PolicyConfig, lookup func(string) *v1.Policy) []error {
	var errs []error
	for _, s := range []struct {
		set Set
		b   *v1.PolicyBindings
	}{{SetAllOf, c.Spec.AllOf}, {SetOneOf, c.Spec.OneOf}} {
		if s.b == nil {
			continue
		}
		prefix := "spec." + string(s.set)
		errs = append(errs, tierCountErrors(prefix+".default", s.b.Default, lookup)...)
		for _, key := range sortedKeys(s.b.Teams) {
			errs = append(errs, tierCountErrors(fmt.Sprintf("%s.teams[%s]", prefix, key), s.b.Teams[key], lookup)...)
		}
		for _, key := range sortedKeys(s.b.Users) {
			errs = append(errs, tierCountErrors(fmt.Sprintf("%s.users[%s]", prefix, key), s.b.Users[key], lookup)...)
		}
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

// TierOfferedIn reports whether a shared tier is offered to a workspace: in the workspace's cluster,
// and for the default tier of a workspace made by the migration, to that workspace alone.
func TierOfferedIn(p *v1.Policy, ws *v1.Workspace) bool {
	if !p.IsSharedTier() {
		return false
	}
	if cluster := TierCluster(p); cluster != "" && cluster != ws.Spec.Cluster {
		return false
	}
	return v1.GetLabel(p, v1.PolicyTypeLabel) != v1.PolicyTypeWorkspaceDefault ||
		v1.GetLabel(p, v1.PolicyWorkspaceLabel) == ws.Name
}

// TierNameClash reports whether two shared tiers have the same name in overlapping clusters and set
// the same rule for a workload kind. Policies of one name that set different rules or kinds are the
// components of one tier, e.g. a resource ceiling and a timeout ceiling for training kinds.
func TierNameClash(a, b *v1.Policy) bool {
	if !a.IsSharedTier() || !b.IsSharedTier() || a.Name == b.Name || a.Spec.Tier.Name != b.Spec.Tier.Name {
		return false
	}
	ca, cb := TierCluster(a), TierCluster(b)
	return (ca == "" || cb == "" || ca == cb) && overlappingRule(a, b) != ""
}

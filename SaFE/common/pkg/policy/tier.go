/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"fmt"
	"slices"
	"strings"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// personRules are the rules of one person, the only ones a tier or a personal policy may set.
var personRules = []string{RuleMaxResources, RuleMaxRuntime, RuleLowUtilization, RuleIdleTime}

// validateKind checks a tier or a personal policy: it applies to every workload kind and sets only
// the rules of one person.
func validateKind(p *v1.Policy) []error {
	var kind string
	switch {
	case p.IsTier() && p.IsPersonal():
		return []error{fmt.Errorf("metadata.labels: a policy is either a tier or the personal policy of a user, not both")}
	case p.IsTier():
		kind = "a tier"
	case p.IsPersonal():
		kind = "a personal policy"
	default:
		return nil
	}
	var errs []error
	if len(p.Spec.WorkloadKinds) > 0 {
		errs = append(errs, fmt.Errorf("spec.workloadKinds: %s applies to every workload kind, key maxRuntime by scope instead", kind))
	}
	for _, rule := range SetRules(&p.Spec.Rules) {
		if !slices.Contains(personRules, rule.Name) {
			errs = append(errs, fmt.Errorf("spec.rules.%s: %s may only set the rules of one person: [%s]",
				rule.Name, kind, strings.Join(personRules, ", ")))
		}
	}
	return errs
}

// kindPlacementErrors reports a tier or a personal policy bound where it may not be: a tier only in
// allOf, a personal policy only at oneOf.users of its user in the config of its workspace.
func kindPlacementErrors(path string, p *v1.Policy, place Bound, target v1.PolicyTarget) []error {
	switch {
	case p.IsTier() && place.Set != SetAllOf:
		return []error{fmt.Errorf("%s: Policy %s is a tier, which may only be bound in %s", path, p.Name, SetAllOf)}
	case p.IsPersonal():
		ws, user := p.PersonalOwner()
		if place.Set != SetOneOf || place.Level != LevelUser || place.Key != user ||
			target.Kind != v1.PolicyTargetWorkspace || target.Name != ws {
			return []error{fmt.Errorf("%s: Policy %s is the personal policy of %s in workspace %s, which may only be bound at %s.users[%s] of that workspace",
				path, p.Name, user, ws, SetOneOf, user)}
		}
	}
	return nil
}

// positionError reports a position that binds more than one tier or more than one personal policy.
func positionError(prefix string, policies []*v1.Policy) error {
	var tiers, personal []string
	for _, p := range policies {
		switch {
		case p.IsTier():
			tiers = append(tiers, p.Name)
		case p.IsPersonal():
			personal = append(personal, p.Name)
		}
	}
	switch {
	case len(tiers) > 1:
		return fmt.Errorf("%s: binds more than one tier (%s); a position takes at most one", prefix, strings.Join(tiers, ", "))
	case len(personal) > 1:
		return fmt.Errorf("%s: binds more than one personal policy (%s); a user has one per workspace",
			prefix, strings.Join(personal, ", "))
	}
	return nil
}

// positionErrors checks one position with positionError.
func positionErrors(prefix string, names []string, lookup func(string) *v1.Policy) []error {
	var policies []*v1.Policy
	seen := map[string]bool{}
	for _, name := range names {
		if p := lookup(name); p != nil && !seen[name] {
			seen[name] = true
			policies = append(policies, p)
		}
	}
	if err := positionError(prefix, policies); err != nil {
		return []error{err}
	}
	return nil
}

// PositionErrors checks that no position of the config binds more than one tier or personal policy.
func PositionErrors(c *v1.PolicyConfig, lookup func(string) *v1.Policy) []error {
	var errs []error
	for _, s := range []struct {
		set Set
		b   *v1.PolicyBindings
	}{{SetAllOf, c.Spec.AllOf}, {SetOneOf, c.Spec.OneOf}} {
		if s.b == nil {
			continue
		}
		prefix := "spec." + string(s.set)
		errs = append(errs, positionErrors(prefix+".default", s.b.Default, lookup)...)
		for _, key := range sortedKeys(s.b.Teams) {
			errs = append(errs, positionErrors(fmt.Sprintf("%s.teams[%s]", prefix, key), s.b.Teams[key], lookup)...)
		}
		for _, key := range sortedKeys(s.b.Users) {
			errs = append(errs, positionErrors(fmt.Sprintf("%s.users[%s]", prefix, key), s.b.Users[key], lookup)...)
		}
	}
	return errs
}

// LabelErrors reports the labels of a policy that contradict each other.
func LabelErrors(p *v1.Policy) []error {
	var errs []error
	labels := p.GetLabels()
	if v, ok := labels[v1.PolicyTierLabel]; ok && v != v1.TrueStr {
		errs = append(errs, fmt.Errorf("metadata.labels[%s]: only %q", v1.PolicyTierLabel, v1.TrueStr))
	}
	for _, key := range []string{v1.PolicyTierOrderLabel, v1.PolicyTierClusterLabel} {
		if _, ok := labels[key]; ok && !p.IsTier() {
			errs = append(errs, fmt.Errorf("metadata.labels[%s]: only on a tier", key))
		}
	}
	if labels[v1.PolicyUserLabel] != "" && labels[v1.PolicyWorkspaceLabel] == "" {
		errs = append(errs, fmt.Errorf("metadata.labels[%s]: only with %s", v1.PolicyUserLabel, v1.PolicyWorkspaceLabel))
	}
	return errs
}

// TierCluster returns the cluster a tier is offered in, "" for every cluster.
func TierCluster(p *v1.Policy) string {
	return p.GetLabels()[v1.PolicyTierClusterLabel]
}

// TierOfferedIn reports whether a tier is offered to a workspace: every tier of the workspace's
// cluster, and every tier that names no cluster.
func TierOfferedIn(p *v1.Policy, ws *v1.Workspace) bool {
	if !p.IsTier() {
		return false
	}
	cluster := TierCluster(p)
	return cluster == "" || cluster == ws.Spec.Cluster
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// MaxRuntime returns the timeout ceiling in seconds of a workload and the policy it comes from:
// the shortest in allOf, raised to the longest in oneOf, see RuleBounds; -1 in oneOf lifts it. -1 in allOf takes
// no part in the shortest, and with no other value in allOf there is no ceiling. 0 means no
// ceiling; the policy is then the one that lifts it, or nil when no policy sets a ceiling.
func (e *Effective) MaxRuntime(user string, teams []string, kind string) (int, *Bound) {
	allOf, oneOf := e.RuleBounds(user, teams, kind, RuleMaxRuntime)
	value := func(b *Bound) int {
		v, _ := RuntimeOf(&b.Policy.Spec.Rules, kind)
		return v
	}
	var shortest *Bound
	for i := range allOf {
		if v := value(&allOf[i]); v != v1.NoLimit && (shortest == nil || v < value(shortest)) {
			shortest = &allOf[i]
		}
	}
	if shortest == nil {
		if len(allOf) > 0 {
			return 0, &allOf[0]
		}
		return 0, nil
	}
	best := shortest
	for i := range oneOf {
		v := value(&oneOf[i])
		if v == v1.NoLimit {
			return 0, &oneOf[i]
		}
		if v > value(best) {
			best = &oneOf[i]
		}
	}
	return value(best), best
}

// RuntimeOf returns the timeout ceiling a rule set gives a workload kind, the entry of the kind's
// scope, and whether the rule set has that entry.
func RuntimeOf(r *v1.PolicyRules, kind string) (int, bool) {
	scope := ScopeOfKind(kind)
	if r == nil || scope == "" {
		return 0, false
	}
	seconds, ok := r.MaxRuntime[string(scope)]
	return seconds, ok
}

// RuntimeCeiling returns the timeout ceiling in seconds of a workload kind of a user in a
// workspace, 0 for none, and the policy it comes from, nil when no policy sets one.
func RuntimeCeiling(ctx context.Context, c client.Reader, user, workspaceID, kind string) (int, *Bound, error) {
	e, err := Load(ctx, c, workspaceID)
	if err != nil {
		return 0, nil, err
	}
	u, err := loadUser(ctx, c, user)
	if err != nil {
		return 0, nil, err
	}
	seconds, b := e.MaxRuntime(user, TeamsOf(u), kind)
	return seconds, b, nil
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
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

// RuntimeMigrated reports whether the workspace's own config holds its timeout ceilings, so its
// Qos maxRuntime no longer applies.
func RuntimeMigrated(e *Effective) bool {
	return e != nil && e.Source == SourceWorkspace &&
		v1.GetAnnotation(e.Config, v1.PolicyRuntimeMigratedAtAnnotation) != ""
}

// HasRuntime reports whether a Qos maxRuntime sets any timeout ceiling.
func HasRuntime(maxRuntime map[string]int) bool {
	for _, seconds := range maxRuntime {
		if seconds > 0 {
			return true
		}
	}
	return false
}

// LegacyRuntime reports whether the workspace's Qos, or the user's own Qos in the workspace, sets
// a timeout ceiling.
func LegacyRuntime(q *v1.Qos, user *v1.User, workspace string) bool {
	if q != nil && HasRuntime(q.Spec.MaxRuntime) {
		return true
	}
	return user != nil && user.Spec.Qos != nil && HasRuntime(user.Spec.Qos.Workspaces[workspace].MaxRuntime)
}

// ResolveRuntime returns the timeout ceiling of a workload kind of a user in the given teams given
// the Qos value that applied before the policies and whether the Qos sets any ceiling for the user
// in the workspace, see LegacyRuntime. Such a Qos decides every kind, 0 included, until the
// workspace's config holds the ceilings; otherwise the policies decide. The policy is nil when the
// Qos value applies.
func ResolveRuntime(e *Effective, qosSeconds int, legacy bool, user string, teams []string, kind string) (int, *Bound) {
	if legacy && !RuntimeMigrated(e) {
		return qosSeconds, nil
	}
	return e.MaxRuntime(user, teams, kind)
}

// RuntimeCeiling returns the timeout ceiling in seconds of a workload kind of a user in a
// workspace, 0 for none, and the policy it comes from, nil when it comes from the Qos. When
// QuotaFromPolicies it comes from the policies alone. Otherwise, with
// workload.policy_max_runtime_enable off it is the Qos value alone.
func RuntimeCeiling(ctx context.Context, c client.Reader, user, workspaceID, kind string) (int, *Bound, error) {
	var e *Effective
	if commonconfig.IsWorkloadPolicyQuotaEnable() {
		var err error
		if e, err = Load(ctx, c, workspaceID); err != nil {
			return 0, nil, err
		}
		if QuotaFromPolicies(e) {
			u, err := loadUser(ctx, c, user)
			if err != nil {
				return 0, nil, err
			}
			seconds, b := e.MaxRuntime(user, TeamsOf(u), kind)
			return seconds, b, nil
		}
	}
	u, q, err := qos.LoadUserAndQos(ctx, c, user, workspaceID)
	if err != nil {
		return 0, nil, err
	}
	seconds := qos.Resolve(u, q, workspaceID, string(ScopeOfKind(kind))).RuntimeSeconds
	if !commonconfig.IsWorkloadPolicyMaxRuntimeEnable() {
		return seconds, nil, nil
	}
	if e == nil {
		if e, err = Load(ctx, c, workspaceID); err != nil {
			return 0, nil, err
		}
	}
	seconds, b := ResolveRuntime(e, seconds, LegacyRuntime(q, u, workspaceID), user, TeamsOf(u), kind)
	return seconds, b, nil
}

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
// the shortest in allOf, raised to the longest in oneOf; -1 in oneOf lifts it. -1 in allOf takes
// no part in the shortest, and with no other value in allOf there is no ceiling. 0 means no
// ceiling; the policy is then the one that lifts it, or nil when no policy sets a ceiling.
func (e *Effective) MaxRuntime(user string, teams []string, kind string) (int, *Bound) {
	allOf, oneOf := e.Matched(user, teams, kind)
	allOf, oneOf = WithRule(allOf, RuleMaxRuntime, kind), WithRule(oneOf, RuleMaxRuntime, kind)
	value := func(b *Bound) int { return *b.Policy.Spec.Rules.MaxRuntime }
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

// RuntimeMigrated reports whether the workspace's own config holds its timeout ceilings, so its
// Qos maxRuntime no longer applies.
func RuntimeMigrated(e *Effective) bool {
	return e != nil && e.Source == SourceWorkspace &&
		v1.GetAnnotation(e.Config, v1.PolicyRuntimeMigratedAtAnnotation) != ""
}

// ResolveRuntime returns the timeout ceiling of a workload kind of a user given the Qos value
// that applied before the policies: the Qos value until the workspace's config holds the
// ceilings, unless it is unset, else what the policies decide. The policy is nil when the Qos
// value applies.
func ResolveRuntime(e *Effective, qosSeconds int, user, kind string) (int, *Bound) {
	if !RuntimeMigrated(e) && qosSeconds > 0 {
		return qosSeconds, nil
	}
	return e.MaxRuntime(user, nil, kind)
}

// RuntimeCeiling returns the timeout ceiling in seconds of a workload kind of a user in a
// workspace, 0 for none, and the policy it comes from, nil when it comes from the Qos. With
// workload.policy_max_runtime_enable off it is the Qos value alone.
func RuntimeCeiling(ctx context.Context, c client.Reader, user, workspaceID, kind string) (int, *Bound, error) {
	limits, err := qos.Ceiling(ctx, c, user, workspaceID, string(ScopeOfKind(kind)))
	if err != nil || !commonconfig.IsWorkloadPolicyMaxRuntimeEnable() {
		return limits.RuntimeSeconds, nil, err
	}
	e, err := Load(ctx, c, workspaceID)
	if err != nil {
		return 0, nil, err
	}
	seconds, b := ResolveRuntime(e, limits.RuntimeSeconds, user, kind)
	return seconds, b, nil
}

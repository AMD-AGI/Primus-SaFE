/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

// QuotaMigrated reports whether the workspace's own config holds its quotas, so its Qos and the
// users' own ceilings in it no longer apply.
func QuotaMigrated(e *Effective) bool {
	return e != nil && e.Source == SourceWorkspace && e.Config.MigratedPhase() == v1.PolicyMigratedPhaseB
}

// QuotaBounds returns the policies that make the quota of a user in the given teams: maxResources
// in allOf, teamMaxResources in allOf.teams, and maxResources in oneOf.
func (e *Effective) QuotaBounds(user string, teams []string) (users, teamTotals, oneOf []Bound) {
	allOf, anyOf := e.Matched(user, teams, "")
	for _, b := range WithRule(allOf, RuleTeamMaxResources, "") {
		if b.Level == LevelTeam {
			teamTotals = append(teamTotals, b)
		}
	}
	return WithRule(allOf, RuleMaxResources, ""), teamTotals, WithRule(anyOf, RuleMaxResources, "")
}

// Quota returns the quota of a user in the given teams from the policies: each maxResources in
// allOf must fit, and each teamMaxResources in allOf.teams, unless the request fits one
// maxResources in oneOf. Team members are not filled.
func (e *Effective) Quota(user string, teams []string) qos.Quota {
	users, teamTotals, oneOf := e.QuotaBounds(user, teams)
	var q qos.Quota
	for _, b := range users {
		q.Users = append(q.Users, limitsOf(b.Policy.Spec.Rules.MaxResources))
	}
	for _, b := range teamTotals {
		c := b.Policy.Spec.Rules.TeamMaxResources
		q.Teams = append(q.Teams, qos.TeamLimit{Team: b.Key, CPU: c.CPU, Memory: c.Memory, GPU: c.GPU})
	}
	for _, b := range oneOf {
		q.OneOf = append(q.OneOf, limitsOf(b.Policy.Spec.Rules.MaxResources))
	}
	return q
}

// QuotaOf returns what the requests of a user in a workspace are checked against, and whether it
// comes from the policies. The workspace's Qos and the user's own Qos in it decide while either
// sets a ceiling and the workspace's config is not marked for phase b; otherwise the policies
// decide. withMembers fills the members of each team total.
func QuotaOf(ctx context.Context, c client.Reader, user, workspaceID string, withMembers bool) (qos.Quota, bool, error) {
	u, q, err := qos.LoadUserAndQos(ctx, c, user, workspaceID)
	if err != nil {
		return qos.Quota{}, false, err
	}
	e, err := Load(ctx, c, workspaceID)
	if err != nil {
		return qos.Quota{}, false, err
	}
	fromPolicies := !qos.HasLegacyQuota(u, q, workspaceID) || QuotaMigrated(e)
	var quota qos.Quota
	if fromPolicies {
		quota = e.Quota(user, qos.RecordedTeams(u))
	} else {
		quota = qos.LegacyQuota(u, q, workspaceID)
	}
	if withMembers {
		if err = qos.FillMembers(ctx, c, user, quota.Teams); err != nil {
			return qos.Quota{}, false, err
		}
	}
	return quota, fromPolicies, nil
}

// UserTeams returns the teams the identity service recorded for a user, the ones that teams
// bindings match. A missing user has none.
func UserTeams(ctx context.Context, c client.Reader, user string) ([]string, error) {
	u, _, err := qos.LoadUserAndQos(ctx, c, user, "")
	if err != nil {
		return nil, err
	}
	return qos.RecordedTeams(u), nil
}

func limitsOf(c *v1.ResourceCap) qos.Limits {
	return qos.Limits{CPU: c.CPU, Memory: c.Memory, GPU: c.GPU}
}

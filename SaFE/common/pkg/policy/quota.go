/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
)

// TeamsOf returns the teams recorded on a user, nil for none or a nil user.
func TeamsOf(user *v1.User) []string {
	return quota.RecordedTeams(user)
}

// UserTeams returns the teams recorded on a user, nil when the user does not exist.
func UserTeams(ctx context.Context, c client.Reader, userID string) ([]string, error) {
	user, err := loadUser(ctx, c, userID)
	if err != nil {
		return nil, err
	}
	return TeamsOf(user), nil
}

// TeamsByUser returns the teams recorded on each user that has some.
func TeamsByUser(users []v1.User) map[string][]string {
	out := map[string][]string{}
	for i := range users {
		if teams := TeamsOf(&users[i]); len(teams) > 0 {
			out[users[i].Name] = teams
		}
	}
	return out
}

// loadUser returns the user, nil when it does not exist or the id is empty.
func loadUser(ctx context.Context, c client.Reader, userID string) (*v1.User, error) {
	if userID == "" {
		return nil, nil
	}
	user := &v1.User{}
	if err := c.Get(ctx, client.ObjectKey{Name: userID}, user); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return user, nil
}

// Quota converts the resource ceiling of a user and the totals of the user's teams to the form the
// quota check takes. scope is a workspace scope; it selects the timeout ceiling.
func (e *Effective) Quota(user string, teams []string, scope string) (quota.Limits, []quota.TeamLimit) {
	own := e.MaxResources(user, teams)
	limits := quota.Limits{CPU: own.CPU, Memory: own.Memory, GPU: own.GPU}
	if kinds := KindsOfScope(v1.WorkspaceScope(scope)); len(kinds) > 0 {
		limits.RuntimeSeconds, _ = e.MaxRuntime(user, teams, kinds[0])
	}
	var totals []quota.TeamLimit
	for _, t := range e.TeamTotals(user, teams, own) {
		totals = append(totals, quota.TeamLimit{Team: t.Team, CPU: t.CPU, Memory: t.Memory, GPU: t.GPU})
	}
	return limits, totals
}

// OwnCeilings returns the resource ceiling of a user in a workspace and the totals of the user's
// teams, without their members, from the policies of the workspace.
func OwnCeilings(ctx context.Context, c client.Reader, userID, workspaceID, scope string) (quota.Limits, []quota.TeamLimit, error) {
	e, err := Load(ctx, c, workspaceID)
	if err != nil {
		return quota.Limits{}, nil, err
	}
	user, err := loadUser(ctx, c, userID)
	if err != nil {
		return quota.Limits{}, nil, err
	}
	limits, teams := e.Quota(userID, TeamsOf(user), scope)
	return limits, teams, nil
}

// Ceilings is OwnCeilings with the members of each team filled.
func Ceilings(ctx context.Context, c client.Reader, userID, workspaceID, scope string) (quota.Limits, []quota.TeamLimit, error) {
	limits, teams, err := OwnCeilings(ctx, c, userID, workspaceID, scope)
	if err != nil || len(teams) == 0 {
		return limits, teams, err
	}
	if err = quota.FillMembers(ctx, c, userID, teams); err != nil {
		return quota.Limits{}, nil, err
	}
	return limits, teams, nil
}

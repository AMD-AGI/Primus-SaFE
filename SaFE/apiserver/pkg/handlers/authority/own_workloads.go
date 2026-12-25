/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"slices"
	"strings"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// ErrOwnWorkloadsOnly is the message of the refusal of a route that answers about the workloads of every user.
const ErrOwnWorkloadsOnly = "the user's roles give access to the user's own workloads only"

// WorkloadScope is whose workloads the user of a request may read, by the rules of the user's roles and not by their
// names. The zero value limits nothing.
type WorkloadScope struct {
	userId string
	// ownOnly: the user may read the user's own workloads, and those of others in the workspaces of readable only.
	ownOnly  bool
	readable []string
}

// OwnOnly returns the id of the user when, in the workspace, the user may read the user's own workloads only, and ""
// otherwise. An empty workspace stands for all of them.
func (s *WorkloadScope) OwnOnly(workspace string) string {
	if !s.ownOnly || workspace != "" && slices.Contains(s.readable, workspace) {
		return ""
	}
	return s.userId
}

// Includes reports whether the user may read a workload of the owner in the workspace.
func (s *WorkloadScope) Includes(owner, workspace string) bool {
	userId := s.OwnOnly(workspace)
	return userId == "" || userId == owner
}

// Filter returns the condition for the rows of the workspace, of all when it is empty, that the user may read, by the
// columns of their owner and workspace. It is nil when the user may read every one.
func (s *WorkloadScope) Filter(workspace, ownerColumn, workspaceColumn string) sqrl.Sqlizer {
	userId := s.OwnOnly(workspace)
	switch {
	case userId == "":
		return nil
	case workspace != "" || len(s.readable) == 0:
		return sqrl.Eq{ownerColumn: userId}
	}
	return sqrl.Or{sqrl.Eq{ownerColumn: userId}, sqrl.Eq{workspaceColumn: s.readable}}
}

// WorkloadScope returns the scope of the user of the request. A handler that answers about workloads without an access
// check for each of them limits its answer to it. A user who cannot be read is an error.
func (a *AccessController) WorkloadScope(c *gin.Context) (*WorkloadScope, error) {
	ctx := c.Request.Context()
	user, err := a.GetRequestUser(ctx, c.GetString(common.UserId))
	if err != nil {
		return nil, err
	}
	scope := &WorkloadScope{userId: user.Name}
	var asMember bool
	if scope.ownOnly, asMember = readsOwnWorkloadsOnly(user, a.GetRoles(ctx, user)); scope.ownOnly {
		scope.readable = append(scope.readable, commonuser.GetManagedWorkspace(user)...)
		if asMember {
			scope.readable = append(scope.readable, commonuser.GetWorkspace(user)...)
		}
	}
	return scope, nil
}

// readsOwnWorkloadsOnly reports whether the roles give the user get on the user's own workloads, by a rule that grants it
// to their owner, and not on those of others, by one that grants it to the members of a workspace or to everybody.
// Administrators read all. Roles that say nothing about workloads do not limit the user here, and one that is not among
// roles, because it could not be read, does. The isolated user role limits also while its Role object is missing, and
// next to a role that grants get to the members of a workspace: asMember tells that the user reads the workloads of the
// user's workspaces by that one.
func readsOwnWorkloadsOnly(user *v1.User, roles []*v1.Role) (ownOnly, asMember bool) {
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() {
		return false, false
	}
	ownOnly = len(roles) < len(commonuser.WithoutReplacedRoles(user.Spec.Roles))
	workload := strings.ToLower(v1.WorkloadKind)
	for _, role := range roles {
		for i := range role.Rules {
			r := &role.Rules[i]
			if !slices.Contains(r.Resources, AllResource) && !slices.Contains(r.Resources, workload) ||
				!isMatchVerb([]*v1.PolicyRule{r}, v1.GetVerb) {
				continue
			}
			if len(r.GrantedUsers) == 0 || slices.Contains(r.GrantedUsers, GrantedAllUser) {
				return false, false
			}
			asMember = asMember || slices.Contains(r.GrantedUsers, GrantedWorkspaceUser)
			ownOnly = ownOnly || slices.Contains(r.GrantedUsers, GrantedOwner)
		}
	}
	if commonuser.ReplacesBaseRoles(user.Spec.Roles) {
		return true, asMember
	}
	return ownOnly && !asMember, false
}

// RequireOthersWorkloads refuses a user who may read the user's own workloads only, for a route that answers about the
// workloads of every workspace and cannot tell whose they are. It runs after AuthenticateRequest.
func RequireOthersWorkloads(c *gin.Context) error {
	cli := accessClient()
	if cli == nil {
		return commonerrors.NewInternalError("failed to check the user's access")
	}
	scope, err := (&AccessController{Client: cli}).WorkloadScope(c)
	if err != nil {
		return err
	}
	if scope.OwnOnly("") != "" {
		return commonerrors.NewForbidden(ErrOwnWorkloadsOnly)
	}
	return nil
}

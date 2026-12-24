/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// ErrOwnWorkloadsOnly is the message of the refusal of a route that answers about the workloads of every user.
const ErrOwnWorkloadsOnly = "the user's roles give access to the user's own workloads only"

// readsOthersWorkloads reports whether the user may read workloads of other users in some workspace. It reads the
// rules of the roles, not their names: a rule grants get on workload to the members of a workspace or to everybody.
// Administrators and the managers of a workspace may, as HoldsNoAccess takes them.
func readsOthersWorkloads(user *v1.User, roles []*v1.Role) bool {
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() || len(commonuser.GetManagedWorkspace(user)) > 0 {
		return true
	}
	workload := strings.ToLower(v1.WorkloadKind)
	for _, role := range roles {
		for i := range role.Rules {
			r := &role.Rules[i]
			if (slices.Contains(r.Resources, AllResource) || slices.Contains(r.Resources, workload)) &&
				(len(r.GrantedUsers) == 0 || slices.Contains(r.GrantedUsers, GrantedAllUser) ||
					slices.Contains(r.GrantedUsers, GrantedWorkspaceUser)) &&
				isMatchVerb([]*v1.PolicyRule{r}, v1.GetVerb) {
				return true
			}
		}
	}
	return false
}

// OwnWorkloadsOnly returns the id of the user of the request when the user's roles give access to the user's own
// workloads only, and "" when they give access to those of others too. A handler that answers about workloads without
// an access check for each of them limits its answer to that user. A user who cannot be read is an error.
func (a *AccessController) OwnWorkloadsOnly(c *gin.Context) (string, error) {
	ctx := c.Request.Context()
	user, err := a.GetRequestUser(ctx, c.GetString(common.UserId))
	if err != nil || readsOthersWorkloads(user, a.GetRoles(ctx, user)) {
		return "", err
	}
	return user.Name, nil
}

// RequireOthersWorkloads refuses a user whose roles give access to the user's own workloads only, for a route that
// answers about the workloads of every user and cannot tell whose they are. It runs after AuthenticateRequest.
func RequireOthersWorkloads(c *gin.Context) error {
	cli := accessClient()
	if cli == nil {
		return commonerrors.NewInternalError("failed to check the user's access")
	}
	userId, err := (&AccessController{Client: cli}).OwnWorkloadsOnly(c)
	if err != nil {
		return err
	}
	if userId != "" {
		return commonerrors.NewForbidden(ErrOwnWorkloadsOnly)
	}
	return nil
}

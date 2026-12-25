/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// ErrOwnWorkloadsOnly is the message of the refusal of a route that answers about the workloads of every user.
const ErrOwnWorkloadsOnly = "the user's roles give access to the user's own workloads only"

// OwnWorkloadsOnly returns the id of the user of the request when the rules of the user's roles grant get on workloads
// to their owner only, and "" when they grant it more widely or say nothing about workloads. A handler that answers
// about workloads without an access check for each of them limits its answer by it. The isolated user role limits the
// user also while its Role object is missing.
func (a *AccessController) OwnWorkloadsOnly(c *gin.Context) (string, error) {
	ctx := c.Request.Context()
	user, err := a.GetRequestUser(ctx, c.GetString(common.UserId))
	if err != nil {
		return "", err
	}
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() {
		return "", nil
	}
	ownOnly := commonuser.ReplacesBaseRoles(user.Spec.Roles)
	workload := strings.ToLower(v1.WorkloadKind)
	for _, role := range a.GetRoles(ctx, user) {
		for i := range role.Rules {
			r := &role.Rules[i]
			if !slices.Contains(r.Resources, AllResource) && !slices.Contains(r.Resources, workload) ||
				!isMatchVerb([]*v1.PolicyRule{r}, v1.GetVerb) {
				continue
			}
			if len(r.GrantedUsers) == 0 || slices.Contains(r.GrantedUsers, GrantedAllUser) ||
				slices.Contains(r.GrantedUsers, GrantedWorkspaceUser) {
				return "", nil
			}
			ownOnly = ownOnly || slices.Contains(r.GrantedUsers, GrantedOwner)
		}
	}
	if !ownOnly {
		return "", nil
	}
	return user.Name, nil
}

// IsolateWorkload marks a workload that an isolated user is about to create (v1.WorkloadNodeVolumesOffAnnotation). The
// admission webhook does it by the stored roles, and does not see a role that only the identity of the request gives yet.
func IsolateWorkload(ctx context.Context, user *v1.User, workload *v1.Workload) {
	if commonuser.ReplacesBaseRoles(extauth.ApplyOverlay(ctx, user).Spec.Roles) {
		v1.SetAnnotation(workload, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	}
}

// RequireOthersWorkloads refuses a user who may read the user's own workloads only, for a route that answers about the
// workloads of every user. It runs after AuthenticateRequest.
func RequireOthersWorkloads(c *gin.Context) error {
	cli := accessClient()
	if cli == nil {
		return commonerrors.NewInternalError("failed to check the user's access")
	}
	own, err := (&AccessController{Client: cli}).OwnWorkloadsOnly(c)
	if err == nil && own != "" {
		err = commonerrors.NewForbidden(ErrOwnWorkloadsOnly)
	}
	return err
}

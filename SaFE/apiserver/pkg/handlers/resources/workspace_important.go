/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
)

// memberParam is the path parameter naming the member user of a workspace.
const memberParam = "member"

// SetWorkspaceImportantUser handles PUT /workspaces/:name/members/:member/important.
func (h *Handler) SetWorkspaceImportantUser(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.setWorkspaceImportantUser(c, true) })
}

// UnsetWorkspaceImportantUser handles DELETE /workspaces/:name/members/:member/important.
func (h *Handler) UnsetWorkspaceImportantUser(c *gin.Context) {
	handle(c, func(c *gin.Context) (interface{}, error) { return h.setWorkspaceImportantUser(c, false) })
}

// setWorkspaceImportantUser marks or unmarks a member of a workspace as an important user of it.
// A system administrator or a manager of the workspace may do so; the user must be a member
// when membership is known.
func (h *Handler) setWorkspaceImportantUser(c *gin.Context, important bool) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	workspace, err := h.getAdminWorkspace(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	targetId := strings.TrimSpace(c.Param(memberParam))
	target, err := h.getAdminUser(ctx, targetId)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(ctx, requestUser)
	if err = h.authUserAction(c, requestUser, target, []string{workspace.Name},
		authority.UserWorkspaceResource, roles, v1.UpdateVerb); err != nil {
		return nil, err
	}
	if commonuser.IsWorkspaceImportant(target, workspace.Name) == important {
		return nil, nil
	}
	err = backoff.ConflictRetry(func() error {
		if important {
			if !h.mayBeWorkspaceMember(ctx, target, workspace.Name) {
				return commonerrors.NewBadRequest(
					fmt.Sprintf("the user %s is not a member of workspace %s", targetId, workspace.Name))
			}
			commonuser.AddImportantWorkspace(target, workspace.Name)
		} else {
			commonuser.RemoveImportantWorkspace(target, workspace.Name)
		}
		updateErr := h.Update(ctx, target)
		if apierrors.IsConflict(updateErr) {
			if target, err = h.getAdminUser(ctx, targetId); err != nil {
				return err
			}
		}
		return updateErr
	}, defaultRetryCount, defaultRetryDelay)
	if err != nil {
		klog.ErrorS(err, "failed to update the important user", "user", targetId, "workspace", workspace.Name)
		return nil, err
	}
	klog.Infof("set the important user, user: %s, workspace: %s, important: %t, request.user: %s",
		targetId, workspace.Name, important, c.GetString(common.UserName))
	return nil, nil
}

// mayBeWorkspaceMember reports whether the user can be a member of the workspace. In external
// mode without recorded groups and teams, membership through them is unknown, so it is true.
func (h *Handler) mayBeWorkspaceMember(ctx context.Context, user *v1.User, workspace string) bool {
	if commonconfig.GetAuthMode() == commonconfig.AuthModeExternal && !recordedIdentityInUse() {
		return true
	}
	effective, _ := h.recordedUser(ctx, user)
	return commonuser.HasWorkspaceRight(effective, workspace)
}

// importantWorkspaceIds returns the IDs of the entries that name a workspace where the user is an
// important user.
func importantWorkspaceIds(user *v1.User, entries []view.WorkspaceEntry) []string {
	result := []string{}
	for _, e := range entries {
		if commonuser.IsWorkspaceImportant(user, e.Id) {
			result = append(result, e.Id)
		}
	}
	return result
}

// importantWorkspaceUsers returns the sorted IDs of the users marked as important users of the
// workspace.
func (h *Handler) importantWorkspaceUsers(ctx context.Context, workspace string) ([]string, error) {
	userList := &v1.UserList{}
	if err := h.List(ctx, userList); err != nil {
		return nil, err
	}
	result := []string{}
	for i := range userList.Items {
		if commonuser.IsWorkspaceImportant(&userList.Items[i], workspace) {
			result = append(result, userList.Items[i].Name)
		}
	}
	sort.Strings(result)
	return result, nil
}

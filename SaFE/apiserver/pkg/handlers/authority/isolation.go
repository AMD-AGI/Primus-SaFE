/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"

	"github.com/gin-gonic/gin"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// IsIsolated reports whether the user holds the isolated user role for the request: stored on the record, as a
// base role, or by a group of the identity ctx carries.
func IsIsolated(ctx context.Context, user *v1.User) bool {
	return user != nil && commonuser.ReplacesBaseRoles(extauth.ApplyOverlay(ctx, user).Spec.Roles)
}

// RefuseIsolated returns the refusal of a route that answers about the workloads or the nodes of others without
// a check of its own, nil when the user of the request is not isolated.
func (a *AccessController) RefuseIsolated(c *gin.Context) error {
	user, err := a.GetRequestUser(c.Request.Context(), c.GetString(common.UserId))
	if err != nil {
		return err
	}
	if IsIsolated(c.Request.Context(), user) {
		return commonerrors.NewForbidden("this operation is not available to an isolated user")
	}
	return nil
}

// IsolateWorkload keeps the node paths of the template out of a workload an isolated user is about to create
// (v1.WorkloadNodeVolumesOffAnnotation). The admission webhook does it for a role the user's record stores, and
// does not see one that only the identity of the request grants.
func IsolateWorkload(ctx context.Context, user *v1.User, workload *v1.Workload) {
	if IsIsolated(ctx, user) {
		v1.SetAnnotation(workload, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	}
}

// CheckIsolation refuses an isolated user a workload that may mount node paths of its template, because it was
// created before the user was isolated. It is the condition for changing a workload and for opening a session
// in it. Nothing is refused to another user.
func CheckIsolation(ctx context.Context, user *v1.User, workload *v1.Workload) error {
	if !IsIsolated(ctx, user) || v1.IsNodeVolumesOff(workload) {
		return nil
	}
	return commonerrors.NewForbidden("the workload was created before the user was isolated: create it again")
}

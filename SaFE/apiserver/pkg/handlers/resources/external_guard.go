/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
)

// With auth.mode external the identity provider owns sign-in, accounts, API keys and
// platform roles, so the apiserver stops offering the ways of creating them itself:
// password and SSO sign-in (POST /login), registration (POST /users), API key creation,
// granting a platform role to a user and setting a password. There is no exception
// for local accounts; backing out of the external mode is a configuration change
// (auth.mode back to builtin), not a local sign-in. Deleting an API key is not refused:
// the keys issued before the switch keep authenticating through the built-in entry, and
// revoking one must stay possible. Nothing here applies in builtin mode, the default.

// refuseExternal returns the 403 for an operation that is not available in external
// mode, or nil in builtin mode.
func refuseExternal(operation string) error {
	if commonconfig.GetAuthMode() != commonconfig.AuthModeExternal {
		return nil
	}
	return commonerrors.NewForbidden(operation + " is not available: authentication is managed by an external identity provider")
}

// refuseExternalPasswordChange refuses a patch that carries a password. There are no
// passwords in external mode: the console no longer offers one, and a password set here would
// be one its owner does not know about, waiting for the day auth.mode goes back to builtin.
func refuseExternalPasswordChange(req *view.PatchUserRequest) error {
	if req.Password == nil {
		return nil
	}
	return refuseExternal("changing a password")
}

// refuseExternalRoleChange refuses a patch that grants a platform role a user does not
// hold in the stored record. A patch that leaves the platform roles as they are, such as
// one that only echoes the roles back or changes the workspaces, is not a grant, and
// neither is one that removes a stored platform role: external mode ignores the stored
// platform roles, so removing one cleans up a stale record (it would otherwise count
// again if auth.mode went back to builtin) and gives nobody more access. The isolated user role
// is neither granted nor removed here: the identity decides it.
func refuseExternalRoleChange(target *v1.User, req *view.PatchUserRequest) error {
	if req.Roles == nil {
		return nil
	}
	for _, role := range extauth.PlatformRoles {
		if v1.IsContainRole(*req.Roles, role) && !v1.IsContainRole(target.Spec.Roles, role) {
			return refuseExternal("granting platform roles")
		}
	}
	if v1.IsContainRole(*req.Roles, v1.IsolatedUserRole) != v1.IsContainRole(target.Spec.Roles, v1.IsolatedUserRole) {
		return refuseExternal("changing the role " + string(v1.IsolatedUserRole))
	}
	return nil
}

// refuseExternalRestrictionChange refuses a patch that changes the restricted type of a user. In
// external mode the identity provider decides whether a user is frozen and SCIM applies it; a patch
// that echoes the stored value back is not a change, and the value is dropped from it so that the
// patch never writes the restricted type. Builtin mode leaves the patch as it is.
func refuseExternalRestrictionChange(target *v1.User, req *view.PatchUserRequest) error {
	if req.RestrictedType == nil || commonconfig.GetAuthMode() != commonconfig.AuthModeExternal {
		return nil
	}
	if *req.RestrictedType != target.Spec.RestrictedType {
		return refuseExternal("changing the restricted type")
	}
	req.RestrictedType = nil
	return nil
}

// dropGrantedWorkspaces removes from a patch's workspace list the workspaces the request's
// identity grants the target and the record does not store. The row the console shows for the
// caller's own account lists what their groups grant, so an edit that adds one workspace sends
// those back with it; storing them would keep them after the groups change and the record would
// diverge from the identity provider (see extauth.ApplyOverlay: the mapped workspaces are never
// written). A workspace the record already stores stays, granted or not: it is the record's.
// A request without an overlay, as in builtin mode, is left as it is.
func dropGrantedWorkspaces(ctx context.Context, target *v1.User, req *view.PatchUserRequest) {
	if req.Workspaces == nil {
		return
	}
	granted := extauth.GrantedWorkspaces(ctx, target)
	if len(granted) == 0 {
		return
	}
	kept := keepUngranted(*req.Workspaces, granted, commonuser.GetWorkspace(target))
	req.Workspaces = &kept
}

// dropGrantedAdditions removes from an incremental add the workspaces the request's identity
// grants the target and the record does not store, as dropGrantedWorkspaces does for the full
// list. It runs after the named workspaces are authorized, so a refused request still fails.
func dropGrantedAdditions(ctx context.Context, target *v1.User, req *view.PatchUserRequest) {
	if req.AddWorkspaces == nil {
		return
	}
	granted := extauth.GrantedWorkspaces(ctx, target)
	if len(granted) == 0 {
		return
	}
	kept := keepUngranted(*req.AddWorkspaces, granted, commonuser.GetWorkspace(target))
	req.AddWorkspaces = &kept
}

// keepUngranted returns the ids that are not granted-only: a granted id the record stores stays.
func keepUngranted(ids, granted, stored []string) []string {
	kept := make([]string, 0, len(ids))
	for _, ws := range ids {
		if slice.Contains(granted, ws) && !slice.Contains(stored, ws) {
			continue
		}
		kept = append(kept, ws)
	}
	return kept
}

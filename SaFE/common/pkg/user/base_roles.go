/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package user

import (
	"strings"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

// BaseRoles returns the roles every user who is not a system administrator holds, from
// users.base_roles. It is [default] unless the deployment says otherwise, which is what the
// platform has always done, so an unconfigured deployment sees no change.
//
// A name that is a platform role (system-admin, system-admin-readonly) or the workspace-admin
// marker is ignored: a base role is held by everyone, and these are granted to people one by
// one (the identity provider owns the platform roles; the admission webhook strips
// workspace-admin). Blank names and repeats are dropped. A list left empty by that, or by
// the operator, is the default: a user cannot be created without a role.
//
// The list is read on every call, so a reloaded configuration applies to the next request.
func BaseRoles() []v1.UserRole {
	var roles []v1.UserRole
	seen := map[v1.UserRole]bool{}
	for _, name := range commonconfig.GetUserBaseRoles() {
		role := v1.UserRole(strings.TrimSpace(name))
		if role == "" || seen[role] || role == v1.SystemAdminRole ||
			role == v1.SystemAdminReadonlyRole || role == v1.WorkspaceAdminRole {
			continue
		}
		seen[role] = true
		roles = append(roles, role)
	}
	if len(roles) == 0 {
		return []v1.UserRole{v1.DefaultRole}
	}
	return roles
}

// ReplacesBaseRoles reports whether roles contain the isolated user role, which is held in place of
// the base roles and the default role: these would give the access back that it leaves out.
func ReplacesBaseRoles(roles []v1.UserRole) bool {
	return v1.IsContainRole(roles, v1.IsolatedUserRole)
}

// WithoutReplacedRoles returns roles without the base roles and the default role when
// ReplacesBaseRoles, and roles as they are otherwise.
func WithoutReplacedRoles(roles []v1.UserRole) []v1.UserRole {
	if !ReplacesBaseRoles(roles) {
		return roles
	}
	replaced := append(BaseRoles(), v1.DefaultRole)
	kept := make([]v1.UserRole, 0, len(roles))
	for _, r := range roles {
		if r == v1.IsolatedUserRole || !v1.IsContainRole(replaced, r) {
			kept = append(kept, r)
		}
	}
	return kept
}

// IsolateRoles returns roles with the isolated user role in place of the default role and the base roles, when one of
// these gives access: the role that reads the own record only gives none, and nothing is put in its place.
func IsolateRoles(roles []v1.UserRole) []v1.UserRole {
	replaced := append(BaseRoles(), v1.DefaultRole)
	for _, r := range roles {
		if r != v1.SelfReadRole && v1.IsContainRole(replaced, r) {
			return WithoutReplacedRoles(append(append([]v1.UserRole{}, roles...), v1.IsolatedUserRole))
		}
	}
	return roles
}

// MissingBaseRoles returns the base roles that roles does not contain, in the order of
// BaseRoles. It is empty when the user already holds them all, or a role in place of them.
func MissingBaseRoles(roles []v1.UserRole) []v1.UserRole {
	if ReplacesBaseRoles(roles) {
		return nil
	}
	var missing []v1.UserRole
	for _, base := range BaseRoles() {
		if !v1.IsContainRole(roles, base) {
			missing = append(missing, base)
		}
	}
	return missing
}

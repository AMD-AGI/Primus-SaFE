/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
)

const (
	SystemAdminRequired = "System administrator privileges are required"
)

var (
	accessOnce           sync.Once
	accessControllerInst *AccessController
)

type AccessController struct {
	client.Client
}

// AccessInput represents the input parameters for access authorization
// It contains all the necessary information to perform an authorization check,
// including the resource being accessed, the action being performed,
// and the user requesting access.
type AccessInput struct {
	// Context is the context for the authorization request, used for passing request-scoped values
	Context context.Context

	// ResourceKind is the kind of target resource being accessed (e.g., "cluster", "node", "workload")
	ResourceKind string

	// ResourceOwner is the owner of target resource, typically the user ID who owns the resource
	ResourceOwner string

	// ResourceName is the name of target resource
	ResourceName string

	// Resource is the actual resource object being accessed, can be nil if only ResourceKind is known
	Resource client.Object

	// Verb is the action being performed on the resource (e.g., create, get, list, update, delete)
	Verb v1.RoleVerb

	// Workspaces is the list of workspace IDs to which the resource belongs
	Workspaces []string

	// UserId is the ID of the user making the request, used to fetch the User object if not provided
	UserId string

	// User is the user object making the request, can be nil if UserId is provided instead
	User *v1.User

	// Roles is the list of roles assigned to the requesting user
	Roles []*v1.Role
}

// NewAccessController creates and returns a singleton instance of AccessController.
func NewAccessController(cli client.Client) *AccessController {
	accessOnce.Do(func() {
		accessControllerInst = &AccessController{
			Client: cli,
		}
	})
	return accessControllerInst
}

// Authorize performs authorization check for a user request.
// It retrieves user and roles if not provided, then validates if the user
// has permission to perform the requested action on the resource.
func (a *AccessController) Authorize(in AccessInput) error {
	if err := a.resolveUserAndRoles(&in); err != nil {
		return err
	}
	return a.authorize(in)
}

// Allowed reports whether Authorize would allow the request, without logging or counting a
// refusal. It is for a caller that asks what a user may see, for example to narrow a list to what
// the user's roles grant, rather than one that refuses a request. The error is the one Authorize
// returns when the user cannot be loaded.
func (a *AccessController) Allowed(in AccessInput) (bool, error) {
	if err := a.resolveUserAndRoles(&in); err != nil {
		return false, err
	}
	if in.User.IsRestricted() {
		return false, nil
	}
	isOwner, isWorkspaceUser := a.determineOwnership(&in)
	resourceKind, resourceName := a.extractResourceInfo(in)
	return a.rolesGrant(in, resourceKind, resourceName, isOwner, isWorkspaceUser), nil
}

// resolveUserAndRoles fills in the request user, as this request sees it, and the user's roles
// when the input does not carry them.
func (a *AccessController) resolveUserAndRoles(in *AccessInput) error {
	if in.User == nil {
		var err error
		if in.User, err = a.GetRequestUser(in.Context, in.UserId); err != nil {
			return err
		}
	}
	in.User = extauth.ApplyOverlay(in.Context, in.User)
	if len(in.Roles) == 0 {
		in.Roles = a.GetRoles(in.Context, in.User)
	}
	return nil
}

// CanViewModel reports whether a user may see a model given its owner and workspace: a public
// model (empty workspace) is visible to everyone, any other to its owner, the members of its
// workspace and system administrators, read-only ones included.
func CanViewModel(user *v1.User, owner, workspace string) bool {
	if workspace == "" {
		return true
	}
	if user == nil {
		return false
	}
	if user.IsSystemAdmin() || user.IsSystemAdminReadonly() {
		return true
	}
	if owner != "" && user.Name == owner {
		return true
	}
	return commonuser.HasWorkspaceRight(user, workspace)
}

// AuthorizeSystemAdmin checks if the user has system administrator privileges.
// Returns an error if the user is restricted or is not a system admin.
func (a *AccessController) AuthorizeSystemAdmin(in AccessInput, readOnlyAllowed bool) error {
	if in.User == nil {
		var err error
		if in.User, err = a.GetRequestUser(in.Context, in.UserId); err != nil {
			return err
		}
	}
	in.User = extauth.ApplyOverlay(in.Context, in.User)
	if err := a.checkUserStatus(in.User); err != nil {
		return err
	}
	if in.User.IsSystemAdmin() {
		return nil
	}
	if readOnlyAllowed && in.User.IsSystemAdminReadonly() {
		return nil
	}
	return commonerrors.NewForbidden(SystemAdminRequired)
}

// GetRequestUser retrieves a user object by userId from the k8s cluster, as this request
// sees it: in external mode the roles and workspaces the request's identity maps to are
// already merged in (extauth.ApplyOverlay), so a check made on the returned user, such as
// IsSystemAdmin or HasWorkspaceRight, agrees with Authorize. ctx must be the request's
// context; the overlay lives only there. The result is a copy for reading: it must never be
// written back to the cluster, because that would store what the identity only lent for
// this request. A caller that updates the user reads the record itself.
// Returns an error if the userId is empty or the user doesn't exist.
func (a *AccessController) GetRequestUser(ctx context.Context, userId string) (*v1.User, error) {
	if userId == "" {
		return nil, commonerrors.NewBadRequest("the request userId is empty")
	}
	user := &v1.User{}
	err := a.Get(ctx, client.ObjectKey{Name: userId}, user)
	if err != nil {
		return nil, commonerrors.NewUserNotRegistered(userId)
	}
	return extauth.ApplyOverlay(ctx, user), nil
}

// GetRoles retrieves all roles associated with a user.
// Fetches role objects based on the role names specified in the user spec.
func (a *AccessController) GetRoles(ctx context.Context, user *v1.User) []*v1.Role {
	if user == nil {
		return nil
	}
	var result []*v1.Role
	// In external mode: the roles the request's groups map to, never stored.
	user = extauth.ApplyOverlay(ctx, user)
	// A record written before the admission webhook knew the role in place of the default role can hold both.
	for _, r := range commonuser.WithoutReplacedRoles(user.Spec.Roles) {
		role := &v1.Role{}
		err := a.Get(ctx, client.ObjectKey{Name: string(r)}, role)
		if err != nil {
			klog.ErrorS(err, "failed to get user role", "user", user.Name, "role", r)
			continue
		}
		result = append(result, role)
	}
	return result
}

// authorize is the core authorization logic that checks if a user has permission
// to perform an action on a resource based on their roles and permissions.
func (a *AccessController) authorize(in AccessInput) error {
	if err := a.checkUserStatus(in.User); err != nil {
		return err
	}
	isOwner, isWorkspaceUser := a.determineOwnership(&in)
	resourceKind, resourceName := a.extractResourceInfo(in)
	if a.rolesGrant(in, resourceKind, resourceName, isOwner, isWorkspaceUser) {
		return nil
	}
	klog.Errorf("failed to authorize user(%s) to %s %s/%s, workspace: %s, isOwner: %t, isWorkspaceUser: %t",
		in.User.Name, in.Verb, resourceKind, resourceName, in.Workspaces, isOwner, isWorkspaceUser)
	apimetrics.AuthzDeniedTotal.WithLabelValues(strings.ToLower(resourceKind), string(in.Verb)).Inc()
	return commonerrors.NewForbidden(fmt.Sprintf("The user(%s) is not allowed to %s %s,"+
		" workspace: %s", in.User.Name, in.Verb, resourceKind, in.Workspaces))
}

// rolesGrant reports whether the user's roles grant the verb on the resource (heldRolesGrant). When the request isolates
// the user (extauth.Overlay.Isolate), the roles the user holds without that have to grant it too, so that the isolated
// user role gives nothing they do not.
func (a *AccessController) rolesGrant(in AccessInput,
	resourceKind, resourceName string, isOwner, isWorkspaceUser bool) bool {
	if !a.heldRolesGrant(in, resourceKind, resourceName, isOwner, isWorkspaceUser) {
		return false
	}
	if o := extauth.RequestOverlay(in.Context, in.User); o == nil || !o.Isolate {
		return true
	}
	in.Context = extauth.WithoutIsolation(in.Context)
	user, err := a.GetRequestUser(in.Context, in.User.Name)
	if err != nil {
		return false
	}
	in.User, in.Roles = user, a.GetRoles(in.Context, user)
	return a.heldRolesGrant(in, resourceKind, resourceName, isOwner, isWorkspaceUser)
}

// heldRolesGrant reports whether one of the user's roles, the workspace administrator role in a
// workspace the user manages, or the important user role in a workspace where the user is a
// member and an important user, grants the verb on the resource. The important user role grants no
// privileged workloads to an isolated user, because these reach the containers of others on the node.
func (a *AccessController) heldRolesGrant(in AccessInput,
	resourceKind, resourceName string, isOwner, isWorkspaceUser bool) bool {
	for _, r := range in.Roles {
		// The important user role applies only through the workspace-scoped check below.
		if r.Name == string(v1.ImportantUserRole) {
			continue
		}
		rules := a.getPolicyRules(r, resourceKind, resourceName, isOwner, isWorkspaceUser)
		if isMatchVerb(rules, in.Verb) {
			return true
		}
	}
	if len(commonuser.GetManagedWorkspace(in.User)) > 0 {
		isWorkspaceManager := false
		if len(in.Workspaces) > 0 && commonuser.HasWorkspaceManagedRight(in.User, in.Workspaces...) {
			isWorkspaceManager = true
		}
		if role, err := a.getWorkspaceAdminRole(in.Context); err == nil {
			rules := a.getPolicyRules(role, resourceKind, resourceName, isOwner, isWorkspaceManager)
			if isMatchVerb(rules, in.Verb) {
				return true
			}
		}
	}
	if isWorkspaceUser && commonuser.IsWorkspaceImportant(in.User, in.Workspaces...) &&
		(resourceKind != WorkloadPrivilegedKind || !IsIsolated(in.Context, in.User)) {
		role := &v1.Role{}
		if err := a.Get(in.Context, client.ObjectKey{Name: string(v1.ImportantUserRole)}, role); err == nil {
			rules := a.getPolicyRules(role, resourceKind, resourceName, isOwner, isWorkspaceUser)
			if isMatchVerb(rules, in.Verb) {
				return true
			}
		}
	}
	return false
}

// checkUserStatus checks UserStatus and returns the result.
func (a *AccessController) checkUserStatus(user *v1.User) error {
	if user.IsRestricted() {
		return commonerrors.NewForbidden(
			fmt.Sprintf("The user is restricted. type: %d", user.Spec.RestrictedType))
	}
	return nil
}

// extractResourceInfo extracts resource kind and name from the input.
// Determines the resource type and identifier for authorization checks.
func (a *AccessController) extractResourceInfo(in AccessInput) (resourceKind, resourceName string) {
	resourceKind = in.ResourceKind
	if resourceKind == "" && in.Resource != nil {
		resourceKind = in.Resource.GetObjectKind().GroupVersionKind().Kind
	}
	resourceKind = strings.ToLower(resourceKind)

	resourceName = in.ResourceName
	if resourceName == "" && in.Resource != nil {
		resourceName = in.Resource.GetName()
	}
	return resourceKind, resourceName
}

// determineOwnership checks if the user is the owner of the resource
// or has workspace-level access to the resource.
func (a *AccessController) determineOwnership(in *AccessInput) (isOwner bool, isWorkspaceUser bool) {
	if in.ResourceOwner == "" && in.Resource != nil {
		in.ResourceOwner = v1.GetUserId(in.Resource)
	}

	if in.ResourceOwner != "" && in.User.Name == in.ResourceOwner {
		isOwner = true
	}

	if len(in.Workspaces) > 0 && commonuser.HasWorkspaceRight(in.User, in.Workspaces...) {
		isWorkspaceUser = true
	}

	return isOwner, isWorkspaceUser
}

// getPolicyRules retrieves applicable policy rules from a role based on
// resource type, ownership, and workspace membership.
func (a *AccessController) getPolicyRules(role *v1.Role,
	resourceKind, resourceName string, isOwner, isWorkspaceUser bool) []*v1.PolicyRule {
	var result []*v1.PolicyRule
	for i, r := range role.Rules {
		if !slice.Contains(r.Resources, AllResource) && !slice.Contains(r.Resources, resourceKind) {
			continue
		}
		isMatch := false
		for _, n := range r.GrantedUsers {
			switch n {
			case GrantedAllUser:
				isMatch = true
			case GrantedOwner:
				if isOwner {
					isMatch = true
				}
			case GrantedWorkspaceUser:
				if isWorkspaceUser {
					isMatch = true
				}
			default:
				if resourceName != "" && n == resourceName {
					isMatch = true
				}
			}
			if isMatch {
				break
			}
		}
		if len(r.GrantedUsers) == 0 || isMatch {
			result = append(result, &role.Rules[i])
		}
	}
	return result
}

// getWorkspaceAdminRole retrieves the workspace administrator role from the system.
// Returns the role object and any error encountered during retrieval.
func (a *AccessController) getWorkspaceAdminRole(ctx context.Context) (*v1.Role, error) {
	role := &v1.Role{}
	err := a.Get(ctx, client.ObjectKey{Name: string(v1.WorkspaceAdminRole)}, role)
	return role, err
}

// isMatchVerb checks if any of the provided policy rules allow the specified verb/action.
// Returns true if the verb is permitted by any rule, false otherwise.
func isMatchVerb(rules []*v1.PolicyRule, verb v1.RoleVerb) bool {
	for _, r := range rules {
		for _, v := range r.Verbs {
			if v == v1.AllVerb || v == verb {
				return true
			}
		}
	}
	return false
}

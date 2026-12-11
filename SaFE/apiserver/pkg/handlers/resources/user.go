/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonqos "github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

const (
	ContentTypeForm = "application/x-www-form-urlencoded"
	// The lifecycle of the user token
	MaxCookieAgeSeconds = 3600 * 24 * 365
)

// CreateUser handles the creation of a new user resource.
// It parses the creation request, generates a user object based on the requester's permissions,
// and persists it in the k8s cluster. Returns the created user ID on success.
func (h *Handler) CreateUser(c *gin.Context) {
	handle(c, h.createUser)
}

// ListUser handles listing user resources with filtering capabilities.
// It retrieves users based on query parameters, applies authorization filtering,
// and returns them in a sorted list with information about workspaces
// that the user can access or manage.
func (h *Handler) ListUser(c *gin.Context) {
	handle(c, h.listUser)
}

// GetUser retrieves detailed information about a specific user with appropriate authorization checks.
func (h *Handler) GetUser(c *gin.Context) {
	handle(c, h.getUser)
}

// GetSelfWorkspaces returns the workspaces the requesting user can access and the ones the user manages.
// It answers for the caller only; the same lists are also part of the user record returned by GetUser.
func (h *Handler) GetSelfWorkspaces(c *gin.Context) {
	handle(c, h.getSelfWorkspaces)
}

// PatchUser handles partial updates to a user resource.
// It authorizes the request based on the specific fields being updated,
// parses update parameters, and applies changes to the specified user.
func (h *Handler) PatchUser(c *gin.Context) {
	handle(c, h.patchUser)
}

// DeleteUser handles deletion of a user resource.
// It authorizes the request and removes the specified user from the system.
func (h *Handler) DeleteUser(c *gin.Context) {
	handle(c, h.deleteUser)
}

// GetUserSettings returns the notification preferences for a user. The caller's own need the right to
// read the caller's own record; another user's need the right to read their identity (administrators).
func (h *Handler) GetUserSettings(c *gin.Context) {
	handle(c, h.getUserSettings)
}

// UpdateUserSettings updates the notification preferences for a user. The caller's own need the right to
// update the caller's own record.
func (h *Handler) UpdateUserSettings(c *gin.Context) {
	handle(c, h.updateUserSettings)
}

func (h *Handler) getUserSettings(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if requestUser == nil {
		return nil, commonerrors.NewUnauthorized("the request user is unknown")
	}
	targetUserId := c.GetString(common.Name)
	var targetUser *v1.User
	if targetUserId == common.UserSelf {
		if err = h.authorizeOwnSettings(c, requestUser, v1.GetVerb); err != nil {
			return nil, err
		}
		targetUser = requestUser
	} else {
		targetUser, err = h.getAdminUser(c.Request.Context(), targetUserId)
		if err != nil {
			return nil, err
		}
		roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
		if err = h.authUserAction(c, requestUser, targetUser,
			commonuser.GetWorkspace(targetUser), authority.UserIdentityResource, roles, v1.GetVerb); err != nil {
			return nil, err
		}
	}
	return &view.UserSettingsResponse{
		EnableNotification: v1.IsUserEnableNotification(targetUser),
	}, nil
}

// authorizeOwnSettings checks that the request user may do verb on the user's own record. The
// notification settings are the user's own, so reading them takes the right to read the record
// (get) and changing them the right to update it: a read-only administrator reads them and cannot
// change them. The check comes first, before the body is read.
//
// What keeps a user whose roles grant nothing but reading the own record off the settings routes is
// the gate every authenticated route starts with (authority.AuthenticateRequest), not this check.
func (h *Handler) authorizeOwnSettings(c *gin.Context, requestUser *v1.User, verb v1.RoleVerb) error {
	return h.accessController.Authorize(authority.AccessInput{
		Context:       c.Request.Context(),
		ResourceKind:  v1.UserKind,
		ResourceName:  requestUser.Name,
		ResourceOwner: requestUser.Name,
		Verb:          verb,
		User:          requestUser,
		UserId:        c.GetString(common.UserId),
	})
}

func (h *Handler) updateUserSettings(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if requestUser == nil {
		return nil, commonerrors.NewUnauthorized("the request user is unknown")
	}
	targetUserId := c.GetString(common.Name)
	if targetUserId == common.UserSelf {
		if err = h.authorizeOwnSettings(c, requestUser, v1.UpdateVerb); err != nil {
			return nil, err
		}
	}
	req := &view.UpdateUserSettingsRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}

	var targetUser *v1.User
	if targetUserId == common.UserSelf {
		// The record, not requestUser: that is the user as this request sees it, with the roles
		// the identity lent it, and the update below must not store them.
		targetUserId = requestUser.Name
		targetUser, err = h.getAdminUser(c.Request.Context(), targetUserId)
		if err != nil {
			return nil, err
		}
	} else {
		targetUser, err = h.getAdminUser(c.Request.Context(), targetUserId)
		if err != nil {
			return nil, err
		}
		roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
		if err = h.authUserAction(c, requestUser, targetUser,
			commonuser.GetWorkspace(targetUser), authority.UserIdentityResource, roles, v1.UpdateVerb); err != nil {
			return nil, err
		}
	}

	if req.EnableNotification != nil {
		if err = backoff.ConflictRetry(func() error {
			if *req.EnableNotification {
				v1.SetAnnotation(targetUser, v1.UserEnableNotificationAnnotation, v1.TrueStr)
			} else {
				v1.RemoveAnnotation(targetUser, v1.UserEnableNotificationAnnotation)
			}
			if innerError := h.Update(c.Request.Context(), targetUser); innerError == nil {
				return nil
			} else {
				if apierrors.IsConflict(innerError) {
					targetUser, _ = h.getAdminUser(c.Request.Context(), targetUserId)
					if targetUser == nil {
						return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("user %s not found", targetUserId))
					}
				}
				return innerError
			}
		}, defaultRetryCount, defaultRetryDelay); err != nil {
			return nil, err
		}
	}
	klog.Infof("update user settings, target.user: %s, request.user: %s", targetUserId, c.GetString(common.UserName))
	return nil, nil
}

// Login handles user authentication and token generation.
// Supports different login types and generates authentication tokens for successful logins.
// Sets cookies for console-based logins.
func (h *Handler) Login(c *gin.Context) {
	handle(c, h.login)
}

// Logout handles user logout by clearing authentication cookies.
// Only applicable for requests from the console interface.
func (h *Handler) Logout(c *gin.Context) {
	handle(c, h.logout)
}

// createUser implements the user creation logic.
// Parses the request, generates a user object with appropriate permissions and settings,
// and creates it in the system.
func (h *Handler) createUser(c *gin.Context) (interface{}, error) {
	if err := refuseExternal("user registration"); err != nil {
		return nil, err
	}
	if commonconfig.IsSSOEnable() {
		return nil, commonerrors.NewInternalError("the user registration is not enabled")
	}
	req := &view.CreateUserRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "fail to parseRequestBody", "body", string(body))
		return nil, err
	}

	c.Set(common.UserId, req.Name)
	c.Set(common.UserName, req.Name)
	c.Set(common.UserType, string(v1.DefaultUserType))

	user := generateUser(req)
	if err = h.Create(c.Request.Context(), user); err != nil {
		return nil, err
	}
	return &view.CreateUserResponse{Id: user.Name}, nil
}

// generateUser creates a new user object based on the creation request.
// Sets user metadata, roles, and properties based on the requester's permissions.
// Handles password encoding and workspace assignments.
func generateUser(req *view.CreateUserRequest) *v1.User {
	user := &v1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonuser.GenerateUserIdByName(req.Name),
			Annotations: map[string]string{
				v1.UserNameAnnotation:      req.Name,
				v1.UserEmailAnnotation:     req.Email,
				v1.UserAvatarUrlAnnotation: req.AvatarUrl,
			},
		},
		Spec: v1.UserSpec{
			Type: v1.DefaultUserType,
		},
	}
	if req.Password != "" {
		user.Spec.Password = stringutil.Base64Encode(req.Password)
	}
	return user
}

// listUser implements the user listing logic.
// Parses query parameters, builds label selectors, retrieves users from the system,
// applies authorization filtering, sorts them, and converts to response format.
func (h *Handler) listUser(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	query, err := parseListUserQuery(c)
	if err != nil {
		return nil, err
	}
	labelSelector := buildListUserSelector(query)
	userList := &v1.UserList{}
	err = h.List(c.Request.Context(), userList, &client.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, err
	}

	result := view.ListUserResponse{}
	if len(userList.Items) > 0 {
		sort.Sort(view.UserSlice(userList.Items))
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	adminView := h.isSystemAdminRequest(c.Request.Context(), requestUser)
	var boundTeams []string
	if query.WorkspaceId != "" {
		boundTeams = h.boundTeamNames(c.Request.Context(), requestUser, query.WorkspaceId)
	}
	for _, item := range userList.Items {
		var sources []string
		if query.WorkspaceId != "" {
			if sources = userWorkspaceSources(&item, query.WorkspaceId, boundTeams); len(sources) == 0 {
				continue
			}
		}
		if h.authUserGet(c, query.WorkspaceId, requestUser, &item, roles, v1.ListVerb) != nil {
			continue
		}
		resp := h.cvtToUserResponseItem(c.Request.Context(), &item)
		resp.Sources = sources
		if !adminView && item.Name != requestUser.Name {
			resp.Qos = nil
		}
		result.Items = append(result.Items, resp)
	}
	result.TotalCount = len(result.Items)
	return result, nil
}

// boundTeamNames returns the names of the teams bound to the workspace, none when it is not found,
// when the recorded teams of users grant no access (recordedIdentityInUse), or when the request user
// may not get the workspace.
func (h *Handler) boundTeamNames(ctx context.Context, requestUser *v1.User, workspaceId string) []string {
	if !recordedIdentityInUse() {
		return nil
	}
	workspace := &v1.Workspace{}
	if err := h.Get(ctx, client.ObjectKey{Name: workspaceId}, workspace); err != nil {
		return nil
	}
	allowed, err := h.accessController.Allowed(authority.AccessInput{
		Context:      ctx,
		ResourceKind: v1.WorkspaceKind,
		Resource:     workspace,
		Verb:         v1.GetVerb,
		Workspaces:   []string{workspace.Name},
		User:         requestUser,
	})
	if err != nil || !allowed {
		return nil
	}
	return teamNames(workspace)
}

// userWorkspaceSources returns how the stored user record reaches the workspace: direct when the
// record lists it, and team:<id> for each recorded team of the user that is bound to it.
func userWorkspaceSources(user *v1.User, workspaceId string, boundTeams []string) []string {
	var sources []string
	if commonuser.HasWorkspaceRight(user, workspaceId) {
		sources = append(sources, sourceDirect)
	}
	recorded := identity.RecordedTeams(user)
	for _, team := range boundTeams {
		if slice.Contains(recorded, team) {
			sources = append(sources, extauth.TeamSourcePrefix+team)
		}
	}
	return sources
}

// authUserGet checks if requestUser has permission to list targetUser.
// System admins or workspace admins always have access. For other users, at least one shared workspace
// with ListVerb permission is required.
func (h *Handler) authUserGet(c *gin.Context, targetWorkspace string,
	requestUser, targetUser *v1.User, roles []*v1.Role, verb v1.RoleVerb) error {
	var workspaces []string
	if targetWorkspace != "" {
		workspaces = append(workspaces, targetWorkspace)
	} else {
		workspaces = commonuser.GetWorkspace(targetUser)
	}

	isAuthGranted := false
	if len(workspaces) == 0 {
		if h.authUserAction(c, requestUser, targetUser, nil, "", roles, verb) == nil {
			isAuthGranted = true
		}
	} else {
		// If the requester and target user share any workspace, info can be fetched
		for _, w := range workspaces {
			if h.authUserAction(c, requestUser, targetUser, []string{w}, "", roles, verb) != nil {
				continue
			}
			isAuthGranted = true
			break
		}
	}
	if !isAuthGranted {
		return commonerrors.NewForbidden(
			fmt.Sprintf("The user is not allowed to %s %s", verb, v1.UserKind))
	}
	return nil
}

// getUser implements the logic for retrieving a single user's information.
// Handles self-retrieval and other user retrieval with appropriate authorization checks.
func (h *Handler) getUser(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	var targetUser *v1.User
	targetUserId := c.GetString(common.Name)
	if targetUserId == common.UserSelf {
		targetUser = requestUser
	} else {
		targetUser, err = h.getAdminUser(c.Request.Context(), targetUserId)
		if err != nil {
			return nil, err
		}
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	if err = h.authUserGet(c, "", requestUser, targetUser, roles, v1.GetVerb); err != nil {
		return nil, err
	}
	resp := h.cvtToUserResponseItem(c.Request.Context(), targetUser)
	if !h.isSystemAdminRequest(c.Request.Context(), requestUser) && targetUser.Name != requestUser.Name {
		resp.Qos = nil
	}
	return resp, nil
}

// isSystemAdminRequest reports whether the request user is a system administrator.
// Only system administrators may read other users' personal qos and low utilization settings.
func (h *Handler) isSystemAdminRequest(ctx context.Context, requestUser *v1.User) bool {
	if requestUser == nil {
		return false
	}
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: ctx,
		User:    requestUser,
	}, false) == nil
}

// getSelfWorkspaces implements the lookup behind GET /users/self/workspaces.
// The caller always gets their own lists, so there is no target user to authorize: the
// request is already authenticated, and the lists say nothing the user record does not.
func (h *Handler) getSelfWorkspaces(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if requestUser == nil {
		return nil, commonerrors.NewUnauthorized("the request user is unknown")
	}
	// As in the user record: in external mode the lists include what the request's
	// groups and teams map to. The copy is only read here, never written back.
	user := extauth.ApplyOverlay(c.Request.Context(), requestUser)
	record, err := h.getAdminUser(c.Request.Context(), requestUser.Name)
	if err != nil {
		return nil, err
	}
	workspaces, managed := h.userWorkspacesWithSources(c.Request.Context(), user, record,
		extauth.RequestOverlay(c.Request.Context(), requestUser))
	// An empty list is [], not null, so a client can read it without a nil check.
	resp := &view.UserWorkspacesResponse{
		Workspaces:          []view.WorkspaceEntry{},
		ManagedWorkspaces:   []view.WorkspaceEntry{},
		ImportantWorkspaces: importantWorkspaceIds(record, workspaces),
	}
	if len(workspaces) > 0 {
		resp.Workspaces = workspaces
	}
	if len(managed) > 0 {
		resp.ManagedWorkspaces = managed
	}
	return resp, nil
}

// patchUser implements partial update logic for a user.
// Parses the patch request, validates authorization for the changes,
// and applies specified updates to the user.
func (h *Handler) patchUser(c *gin.Context) (interface{}, error) {
	req := &view.PatchUserRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "fail to parse request data", "body", string(body))
		return nil, err
	}

	targetUserId := c.GetString(common.Name)
	targetUser, err := h.getAdminUser(c.Request.Context(), targetUserId)
	if err != nil {
		return nil, err
	}
	if err = refuseExternalRoleChange(targetUser, req); err != nil {
		return nil, err
	}
	if err = refuseExternalPasswordChange(req); err != nil {
		return nil, err
	}
	if err = refuseExternalRestrictionChange(targetUser, req); err != nil {
		return nil, err
	}
	if err = validateWorkspaceDelta(req); err != nil {
		return nil, err
	}
	dropGrantedWorkspaces(c.Request.Context(), targetUser, req)
	isChanged, err := h.authUserUpdate(c, targetUser, req)
	if !isChanged || err != nil {
		return nil, err
	}

	if err = backoff.ConflictRetry(func() error {
		held := slices.Clone(commonuser.GetWorkspace(targetUser))
		applyUserPatch(targetUser, req)
		h.grantDefaultForNewWorkspaces(c.Request.Context(), held, targetUser, req)
		if innerError := h.Update(c.Request.Context(), targetUser); innerError == nil {
			return nil
		} else {
			if apierrors.IsConflict(innerError) {
				targetUser, _ = h.getAdminUser(c.Request.Context(), targetUserId)
				if targetUser == nil {
					return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("user %s not found", targetUserId))
				}
			}
			return innerError
		}
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update user", "name", targetUser.Name)
		return nil, err
	}
	klog.Infof("patch user, target.user: %s, request.user: %s, request: %s",
		targetUserId, c.GetString(common.UserName), string(jsonutils.MarshalSilently(req)))
	return nil, nil
}

// workspaceOnlyQos stores per-workspace ceilings. A qos without workspaces clears the user's ceilings.
// Memory is stored the same way as a workspace Qos.
func workspaceOnlyQos(qos *v1.UserQos) *v1.UserQos {
	if qos == nil || len(qos.Workspaces) == 0 {
		return nil
	}
	copied := qos.DeepCopy()
	for id, scope := range copied.Workspaces {
		scope.MaxResources = view.NormalizeQosResources(scope.MaxResources)
		copied.Workspaces[id] = scope
	}
	return copied
}

// rejectNewPersonalRuntime refuses a personal timeout ceiling that is not stored already once the
// timeout ceilings come from Policies, which have none per user. Removing one is accepted.
func rejectNewPersonalRuntime(current, requested *v1.UserQos) error {
	if !commonconfig.IsWorkloadPolicyMaxRuntimeEnable() || requested == nil {
		return nil
	}
	for _, workspace := range slices.Sorted(maps.Keys(requested.Workspaces)) {
		var stored map[string]int
		if current != nil {
			stored = current.Workspaces[workspace].MaxRuntime
		}
		own := requested.Workspaces[workspace].MaxRuntime
		for _, scope := range slices.Sorted(maps.Keys(own)) {
			if own[scope] > 0 && stored[scope] != own[scope] {
				return commonerrors.NewBadRequest(fmt.Sprintf("qos.workspaces[%s].maxRuntime[%s]: personal timeout "+
					"ceilings are no longer supported; the workspace's Policies set the timeout ceiling", workspace, scope))
			}
		}
	}
	return nil
}

// rejectPersonalQuotaChange refuses to change or remove a user's own resource ceiling in a
// workspace whose resource ceilings come from Policies, which hold the users' own ones too.
func (h *Handler) rejectPersonalQuotaChange(ctx context.Context, user *v1.User, requested *v1.UserQos) error {
	ceilings := func(q *v1.UserQos) map[string]*v1.ResourceCap {
		out := map[string]*v1.ResourceCap{}
		if q == nil {
			return out
		}
		for workspace, scope := range q.Workspaces {
			if c := view.NormalizeQosResources(scope.MaxResources); c != nil {
				out[workspace] = c
			}
		}
		return out
	}
	current, wanted := ceilings(user.Spec.Qos), ceilings(requested)
	workspaces := slices.Sorted(maps.Keys(current))
	for workspace := range wanted {
		if _, ok := current[workspace]; !ok {
			workspaces = append(workspaces, workspace)
		}
	}
	slices.Sort(workspaces)
	for _, workspace := range workspaces {
		if reflect.DeepEqual(current[workspace], wanted[workspace]) {
			continue
		}
		qos, err := commonqos.Load(ctx, h.Client, workspace)
		if err != nil {
			return err
		}
		fromPolicies, err := h.quotaFromPolicies(ctx, workspace, user, qos)
		if err != nil {
			return err
		}
		if fromPolicies {
			return commonerrors.NewBadRequest(fmt.Sprintf("qos.workspaces[%s].maxResources: the resource ceilings of "+
				"the workspace are set through Policies now; bind a policy under oneOf.users and allOf.users of its "+
				"config instead", workspace))
		}
	}
	return nil
}

// grantDefaultForNewWorkspaces adds the default role to a user who holds an existing workspace that
// the user did not hold in before. A patch that sets the roles keeps them as given.
func (h *Handler) grantDefaultForNewWorkspaces(ctx context.Context, before []string,
	user *v1.User, req *view.PatchUserRequest) {
	if req.Roles != nil || user == nil {
		return
	}
	for _, w := range commonuser.GetWorkspace(user) {
		if slices.Contains(before, w) {
			continue
		}
		if err := h.Get(ctx, client.ObjectKey{Name: w}, &v1.Workspace{}); err == nil {
			commonuser.AddDefaultRole(user)
			return
		}
	}
}

// applyUserPatch updates the target user with values from the patch request.
// Only modifies fields that are present in the request.
func applyUserPatch(targetUser *v1.User, req *view.PatchUserRequest) {
	if req.Workspaces != nil {
		commonuser.AssignWorkspace(targetUser, *req.Workspaces...)
	}
	if req.AddWorkspaces != nil {
		commonuser.AddWorkspace(targetUser, *req.AddWorkspaces...)
	}
	if req.RemoveWorkspaces != nil {
		for _, id := range *req.RemoveWorkspaces {
			commonuser.RemoveWorkspace(targetUser, id)
		}
	}
	if req.Roles != nil {
		targetUser.Spec.Roles = *req.Roles
	}
	if req.RestrictedType != nil {
		targetUser.Spec.RestrictedType = *req.RestrictedType
		if *req.RestrictedType != v1.UserFrozen {
			v1.RemoveAnnotation(targetUser, identity.DeactivatedAnnotation)
		}
	}
	if req.AvatarUrl != nil {
		v1.SetAnnotation(targetUser, v1.UserAvatarUrlAnnotation, *req.AvatarUrl)
	}
	if req.Password != nil && *req.Password != "" {
		targetUser.Spec.Password = stringutil.Base64Encode(*req.Password)
	}
	if req.Email != nil {
		v1.SetLabel(targetUser, v1.UserEmailMd5Label, stringutil.MD5(*req.Email))
		v1.SetAnnotation(targetUser, v1.UserEmailAnnotation, *req.Email)
	}
	if req.Qos != nil {
		targetUser.Spec.Qos = workspaceOnlyQos(req.Qos)
	}
}

// authUserUpdate validates authorization for user patch operations.
// Checks if the requester has permission to make the requested changes
// based on the fields being modified and the target user.
func (h *Handler) authUserUpdate(c *gin.Context, targetUser *v1.User, req *view.PatchUserRequest) (bool, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return false, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	isChanged := false
	if req.RestrictedType != nil && *req.RestrictedType != targetUser.Spec.RestrictedType ||
		req.Roles != nil && !commonuser.IsRolesEqual(*req.Roles, targetUser.Spec.Roles) {
		if err = h.authUserAction(c, requestUser, targetUser,
			commonuser.GetWorkspace(targetUser), authority.UserIdentityResource, roles, v1.UpdateVerb); err != nil {
			return false, err
		}
		isChanged = true
	}

	if req.Workspaces != nil {
		currentWorkspaces := commonuser.GetWorkspace(targetUser)
		var workspaces []string
		if workspaces2 := slice.Difference(*req.Workspaces, currentWorkspaces); len(workspaces2) > 0 {
			workspaces = append(workspaces, workspaces2...)
		}
		if workspaces2 := slice.Difference(currentWorkspaces, *req.Workspaces); len(workspaces2) > 0 {
			workspaces = append(workspaces, workspaces2...)
		}
		if len(workspaces) > 0 {
			if err = h.authUserAction(c, requestUser, targetUser,
				workspaces, authority.UserWorkspaceResource, roles, v1.UpdateVerb); err != nil {
				return false, err
			}
			isChanged = true
		}
	}

	if req.AddWorkspaces != nil || req.RemoveWorkspaces != nil {
		if err = h.authWorkspaceDelta(c, requestUser, targetUser, req, roles); err != nil {
			return false, err
		}
		// Authorized on every named workspace; a granted-only addition is not stored.
		dropGrantedAdditions(c.Request.Context(), targetUser, req)
		isChanged = isChanged || workspaceDeltaChanges(targetUser, req)
	}

	if req.Qos != nil {
		if err = h.requireSystemAdmin(c); err != nil {
			return false, err
		}
		if err = view.ValidateUserQos(req.Qos); err != nil {
			return false, err
		}
		if err = rejectNewPersonalRuntime(targetUser.Spec.Qos, req.Qos); err != nil {
			return false, err
		}
		if err = h.rejectPersonalQuotaChange(c.Request.Context(), targetUser, req.Qos); err != nil {
			return false, err
		}
		isChanged = true
	}

	if req.Email != nil && *req.Email != v1.GetUserEmail(targetUser) ||
		req.AvatarUrl != nil && *req.AvatarUrl != v1.GetUserAvatarUrl(targetUser) ||
		req.Password != nil && *req.Password != stringutil.Base64Decode(targetUser.Spec.Password) {
		if err = h.authUserAction(c, requestUser, targetUser,
			commonuser.GetWorkspace(targetUser), "", roles, v1.UpdateVerb); err != nil {
			return false, err
		}
		isChanged = true
	}
	return isChanged, nil
}

// validateWorkspaceDelta rejects an incremental workspace patch that is combined with the full
// workspaces list, holds an empty id, or names a workspace in both the add and remove lists.
func validateWorkspaceDelta(req *view.PatchUserRequest) error {
	if req.AddWorkspaces == nil && req.RemoveWorkspaces == nil {
		return nil
	}
	if req.Workspaces != nil {
		return commonerrors.NewBadRequest("addWorkspaces and removeWorkspaces cannot be combined with workspaces")
	}
	var added, removed []string
	if req.AddWorkspaces != nil {
		added = *req.AddWorkspaces
	}
	if req.RemoveWorkspaces != nil {
		removed = *req.RemoveWorkspaces
	}
	for _, id := range append(append([]string{}, added...), removed...) {
		if id == "" {
			return commonerrors.NewBadRequest("the workspace id is empty")
		}
	}
	for _, id := range added {
		if slice.Contains(removed, id) {
			return commonerrors.NewBadRequest("the workspace " + id + " is in both addWorkspaces and removeWorkspaces")
		}
	}
	return nil
}

// authWorkspaceDelta authorizes an incremental workspace patch against exactly the workspaces
// the request names, so the requester must be allowed to update user/workspace on each of them.
func (h *Handler) authWorkspaceDelta(c *gin.Context, requestUser, targetUser *v1.User,
	req *view.PatchUserRequest, roles []*v1.Role) error {
	var named []string
	if req.AddWorkspaces != nil {
		named = append(named, *req.AddWorkspaces...)
	}
	if req.RemoveWorkspaces != nil {
		named = append(named, *req.RemoveWorkspaces...)
	}
	if len(named) == 0 {
		return nil
	}
	return h.authUserAction(c, requestUser, targetUser,
		named, authority.UserWorkspaceResource, roles, v1.UpdateVerb)
}

// workspaceDeltaChanges reports whether an incremental workspace patch changes the stored
// workspaces of the target: an add of a workspace it lacks, or a remove of one it has.
func workspaceDeltaChanges(target *v1.User, req *view.PatchUserRequest) bool {
	current := commonuser.GetWorkspace(target)
	if req.AddWorkspaces != nil {
		for _, id := range *req.AddWorkspaces {
			if !slice.Contains(current, id) {
				return true
			}
		}
	}
	if req.RemoveWorkspaces != nil {
		for _, id := range *req.RemoveWorkspaces {
			if slice.Contains(current, id) {
				return true
			}
		}
	}
	return false
}

// authUserAction performs authorization checks for user-related actions.
// Validates if the requesting user has permission to perform the specified action
// on the target user, considering workspaces and resource types.
func (h *Handler) authUserAction(c *gin.Context, requestUser, targetUser *v1.User,
	workspaces []string, kind string, roles []*v1.Role, verb v1.RoleVerb) error {
	if kind == "" {
		// A user object read through a client does not always carry its kind, and an empty one
		// matches no rule: say it, so the rules that name the user resource always apply.
		kind = v1.UserKind
	}
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: kind,
		Resource:     targetUser,
		Verb:         verb,
		Workspaces:   workspaces,
		User:         requestUser,
		UserId:       c.GetString(common.UserId),
		Roles:        roles,
	}); err != nil {
		return err
	}
	return nil
}

// deleteUser implements user deletion logic.
// Authorizes the request and removes the specified user from the system.
func (h *Handler) deleteUser(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	targetUser, err := h.getAdminUser(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.authUserAction(c, requestUser, targetUser,
		commonuser.GetWorkspace(targetUser), "", nil, v1.DeleteVerb); err != nil {
		return nil, err
	}
	if workspaceIds := commonuser.GetManagedWorkspace(targetUser); len(workspaceIds) > 0 {
		for _, id := range workspaceIds {
			if err = h.removeWorkspaceManager(c.Request.Context(), id, targetUser.Name); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
		}
	}
	if err = h.Delete(c.Request.Context(), targetUser); err != nil {
		return nil, err
	}
	return nil, nil
}

// getAdminUser retrieves a user resource by ID from the admin data plane.
// Returns an error if the user doesn't exist or the ID is empty.
func (h *Handler) getAdminUser(ctx context.Context, userId string) (*v1.User, error) {
	if userId == "" {
		return nil, commonerrors.NewBadRequest("the userId is empty")
	}
	user := &v1.User{}
	err := h.Get(ctx, client.ObjectKey{Name: userId}, user)
	if err != nil {
		klog.ErrorS(err, "failed to get user")
		return nil, err
	}
	return user, nil
}

// ssoTokenInstance is the SSO sign-in the login handler uses, nil when there is none.
var ssoTokenInstance = func() authority.TokenInterface {
	if inst := authority.SSOInstance(); inst != nil {
		return inst
	}
	return nil
}

// login implements user authentication logic.
// Handles different user types and performs authentication based on the request type.
func (h *Handler) login(c *gin.Context) (interface{}, error) {
	query, err := parseLoginQuery(c)
	if err != nil {
		return nil, err
	}
	// External mode signs in at the identity provider only.
	if err = refuseExternal("sign-in through this endpoint"); err != nil {
		c.Set(common.UserId, "login-failed:"+query.Name)
		c.Set(common.UserName, query.Name)
		c.Set(common.UserType, string(query.Type))
		return nil, err
	}
	ssoOn := commonconfig.IsSSOEnable() || commonconfig.IsSSOLoginEnable()
	var tokenInstance authority.TokenInterface
	if query.Type == v1.SSOUserType {
		if !ssoOn {
			return nil, commonerrors.NewInternalError("SSO is not enabled")
		}
		tokenInstance = ssoTokenInstance()
	} else {
		tokenInstance = authority.DefaultTokenInstance()
	}
	if tokenInstance == nil {
		return nil, commonerrors.NewInternalError("failed to get token instance")
	}

	tokenInput := authority.TokenInput{
		Code:         query.Code,
		CodeVerifier: query.CodeVerifier,
		Username:     query.Name,
		Password:     query.Password,
		ClientIP:     c.ClientIP(),
	}
	user, resp, err := tokenInstance.Login(c.Request.Context(), tokenInput)

	if err != nil {
		// Login failed - set attempted username with prefix
		c.Set(common.UserId, "login-failed:"+query.Name)
		c.Set(common.UserName, query.Name)
		c.Set(common.UserType, string(query.Type))
	} else {
		// Login success - set actual user info
		c.Set(common.UserId, user.Name)
		c.Set(common.UserName, v1.GetUserName(user))
		c.Set(common.UserType, string(query.Type))
	}

	if err != nil {
		klog.ErrorS(err, "user login failed", "userName", query.Name, "code", query.Code)
		return nil, err
	}
	result := &view.UserLoginResponse{
		Expire:           resp.Expire,
		Token:            resp.Token,
		UserResponseItem: h.cvtToUserResponseItem(c.Request.Context(), user),
	}
	if query.IsFromConsole {
		setCookie(c, result, query.Type)
	}
	klog.Infof("user login successfully, userName: %s, userId: %s", result.Name, result.Id)
	return result, nil
}

// setCookie sets authentication cookies for logged-in users.
// Configures cookie parameters including expiration time and domain based on user information.
func setCookie(c *gin.Context, userInfo *view.UserLoginResponse, userType v1.UserType) {
	maxAge := 0
	switch {
	case userInfo.Expire < 0:
		maxAge = MaxCookieAgeSeconds
	case userInfo.Expire > 0:
		maxAge = int(userInfo.Expire - time.Now().Unix())
	default:
	}
	// domain := "." + c.Request.Host
	domain := ""
	c.SetCookie(authority.CookieToken, userInfo.Token, maxAge, "/", domain, false, true)
	c.SetCookie(common.UserId, userInfo.Id, maxAge, "/", domain, false, true)
	c.SetCookie(common.UserType, string(userType), maxAge, "/", domain, false, true)
}

// cvtToUserResponseItem converts a user object to a response item format.
// Maps user properties to the appropriate response structure and includes
// workspace information which user can access or manage
func (h *Handler) cvtToUserResponseItem(ctx context.Context, user *v1.User) view.UserResponseItem {
	// In external mode the response shows the roles and workspaces the request's groups
	// map to; the copy is only read here, never written back.
	user = extauth.ApplyOverlay(ctx, user)
	result := view.UserResponseItem{
		Id:             user.Name,
		Name:           v1.GetUserName(user),
		Email:          v1.GetUserEmail(user),
		PreferredName:  v1.GetAnnotation(user, v1.UserPreferredNameAnnotation),
		Type:           user.Spec.Type,
		Roles:          user.Spec.Roles,
		CreationTime:   timeutil.FormatRFC3339(user.CreationTimestamp.Time),
		RestrictedType: user.Spec.RestrictedType,
		AvatarUrl:      v1.GetUserAvatarUrl(user),
		Qos:            user.Spec.Qos,
	}
	result.Workspaces, result.ManagedWorkspaces = h.userWorkspaces(ctx, user, nil)
	result.ImportantWorkspaces = importantWorkspaceIds(user, result.Workspaces)
	return result
}

// workspaceSources returns the sources of the entry of a workspace the user reaches; managed tells
// whether the entry is in the managed list.
type workspaceSources func(workspace *v1.Workspace, managed bool) []string

// userWorkspaces returns the workspaces the user can access and the ones the user manages,
// each as an id and a display name, with the sources that sources gives when it is not nil.
// A system administrator reaches every workspace without being listed in any, so both lists
// are empty for one; a workspace that no longer exists is left out. The user is taken as
// given: apply the request's overlay before calling.
func (h *Handler) userWorkspaces(ctx context.Context, user *v1.User,
	sources workspaceSources) (workspaces, managed []view.WorkspaceEntry) {
	if user.IsSystemAdmin() {
		return nil, nil
	}
	entries := func(ids []string, isManaged bool) []view.WorkspaceEntry {
		var result []view.WorkspaceEntry
		for _, id := range ids {
			workspace := &v1.Workspace{}
			if err := h.Get(ctx, client.ObjectKey{Name: id}, workspace); err != nil {
				continue
			}
			entry := view.WorkspaceEntry{Id: id, Name: v1.GetDisplayName(workspace)}
			if sources != nil {
				entry.Sources = sources(workspace, isManaged)
			}
			result = append(result, entry)
		}
		return result
	}
	return entries(commonuser.GetWorkspace(user), false), entries(commonuser.GetManagedWorkspace(user), true)
}

// logout handles user logout by clearing authentication cookies.
// Only applicable for requests from the console interface.
func (h *Handler) logout(c *gin.Context) (interface{}, error) {
	// In external mode these are the identity provider's session cookies (same names, path and host).
	// The console ends the session at the provider first, so by the time it gets here they are usually
	// gone already; clearing them anyway is what signs the browser out when the provider's logout failed.
	info := &view.UserLoginResponse{}
	setCookie(c, info, "")
	return nil, nil
}

// parseLoginQuery parses and validates the user login request.
// Handles both form-encoded and JSON request formats.
func parseLoginQuery(c *gin.Context) (*view.UserLoginRequest, error) {
	req := &view.UserLoginRequest{}
	contentType := c.ContentType()
	if contentType == ContentTypeForm {
		req.Type = v1.UserType(c.PostForm("type"))
		req.Name = c.PostForm("name")
		req.Password = c.PostForm("password")
		req.Code = c.PostForm("code")
		req.CodeVerifier = c.PostForm("code_verifier")
		req.IsFromConsole = true
	} else {
		_, err := apiutils.ParseRequestBody(c.Request, req)
		if err != nil {
			return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
		}
		req.IsFromConsole = false
	}
	return req, nil
}

// parseListUserQuery parses and validates the query parameters for listing users.
func parseListUserQuery(c *gin.Context) (*view.ListUserRequest, error) {
	query := &view.ListUserRequest{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	return query, nil
}

// buildListUserSelector constructs a label selector based on user list query parameters.
// Used to filter users by name or email criteria.
func buildListUserSelector(query *view.ListUserRequest) labels.Selector {
	var labelSelector = labels.NewSelector()
	if query.Name != "" {
		name := queryUnescape(query.Name)
		req, _ := labels.NewRequirement(v1.UserNameMd5Label, selection.Equals, []string{stringutil.MD5(name)})
		labelSelector = labelSelector.Add(*req)
	}
	if query.Email != "" {
		email := queryUnescape(query.Email)
		req, _ := labels.NewRequirement(v1.UserEmailMd5Label, selection.Equals, []string{stringutil.MD5(email)})
		labelSelector = labelSelector.Add(*req)
	}
	return labelSelector
}

// queryUnescape unescapes URL-encoded query parameters.
// Returns the unescaped string or the original string if unescaping fails.
func queryUnescape(input string) string {
	if unescape, err := url.QueryUnescape(input); err == nil {
		return unescape
	}
	return input
}

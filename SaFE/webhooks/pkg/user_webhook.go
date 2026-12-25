/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	sliceutil "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

// AddUserWebhook registers the user validation and mutation webhooks.
func AddUserWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateMutatePath(v1.UserKind), &webhook.Admission{Handler: &UserMutator{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		decoder:   decoder,
	}})
	(*server).Register(generateValidatePath(v1.UserKind), &webhook.Admission{Handler: &UserValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// UserMutator handles mutation logic for User resources.
type UserMutator struct {
	client.Client
	// apiReader reads without the cache. It confirms that a workspace is gone before the
	// workspace is removed from a user. It may be nil, in which case the cache alone decides.
	apiReader client.Reader
	decoder   admission.Decoder
}

// Handle processes user creation requests and applies default values and normalizations.
func (m *UserMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation == admissionv1.Delete {
		return admission.Allowed("")
	}
	obj := &v1.User{}
	if err := m.decoder.Decode(req, obj); err != nil {
		return handleError(v1.UserKind, err)
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	switch req.Operation {
	case admissionv1.Create:
		m.mutateOnCreation(ctx, obj)
	case admissionv1.Update:
		oldUser := &v1.User{}
		if m.decoder.DecodeRaw(req.OldObject, oldUser) != nil {
			oldUser = nil
		}
		m.mutateOnUpdate(ctx, oldUser, obj)
	}
	marshaledResult, err := json.Marshal(obj)
	if err != nil {
		return handleError(v1.UserKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledResult)
}

// mutateOnCreation applies default values and normalizations during creation.
func (m *UserMutator) mutateOnCreation(ctx context.Context, user *v1.User) {
	m.mutateMetadata(user)
	m.mutateCommon(ctx, user)
	m.mutateManagedWorkspaces(ctx, user, true)
}

// mutateOnUpdate applies mutations during updates.
func (m *UserMutator) mutateOnUpdate(ctx context.Context, oldUser, user *v1.User) {
	m.mutateCommon(ctx, user)
	m.mutateManagedWorkspaces(ctx, user, false)
	clearRemovedImportantWorkspaces(oldUser, user)
}

// clearRemovedImportantWorkspaces removes the user as an important user of the workspaces the
// update removes from the user's stored workspaces.
func clearRemovedImportantWorkspaces(oldUser, user *v1.User) {
	for _, ws := range commonuser.GetWorkspace(oldUser) {
		if !commonuser.HasWorkspaceRight(user, ws) {
			commonuser.RemoveImportantWorkspace(user, ws)
		}
	}
}

// mutateCommon applies mutations to the resource.
func (m *UserMutator) mutateCommon(ctx context.Context, user *v1.User) {
	m.mutateRoles(user)
	m.mutateWorkspace(ctx, user)
	m.mutateImportantWorkspaces(ctx, user)
	m.mutateLabels(user)
}

// mutateImportantWorkspaces removes duplicates and workspaces that no longer exist from the
// workspaces where the user is an important user.
func (m *UserMutator) mutateImportantWorkspaces(ctx context.Context, user *v1.User) {
	allWorkspaces := commonuser.GetImportantWorkspace(user)
	if len(allWorkspaces) == 0 {
		return
	}
	workspaceSet := sets.NewSet()
	validWorkspaces := make([]string, 0, len(allWorkspaces))
	for _, w := range allWorkspaces {
		if workspaceSet.Has(w) {
			continue
		}
		workspaceSet.Insert(w)
		if m.isWorkspaceMissing(ctx, user.Name, w) {
			klog.Infof("remove the non-existent important workspace %s from user %s", w, user.Name)
			continue
		}
		validWorkspaces = append(validWorkspaces, w)
	}
	if !slices.Equal(allWorkspaces, validWorkspaces) {
		commonuser.AssignImportantWorkspace(user, validWorkspaces...)
	}
}

// mutateMetadata applies mutations to the resource.
func (m *UserMutator) mutateMetadata(user *v1.User) {
	if user.Spec.Type == "" {
		user.Spec.Type = v1.DefaultUserType
	}
	v1.SetLabel(user, v1.UserIdLabel, user.Name)
}

// mutateLabels updates user label hashes and the user type label.
func (m *UserMutator) mutateLabels(user *v1.User) {
	if val := v1.GetUserEmail(user); val != "" {
		v1.SetLabel(user, v1.UserEmailMd5Label, stringutil.MD5(val))
	} else {
		v1.RemoveLabel(user, v1.UserEmailMd5Label)
	}
	if val := v1.GetUserName(user); val != "" {
		v1.SetLabel(user, v1.UserNameMd5Label, stringutil.MD5(val))
	} else {
		v1.RemoveLabel(user, v1.UserNameMd5Label)
	}
	v1.SetLabel(user, v1.UserTypeLabel, string(user.Spec.Type))
}

// mutateRoles handles user role mutations including:
// 1. System admin users only keep SystemAdminRole
// 2. Remove duplicate roles
// 3. Filter out WorkspaceAdminRole (not allowed)
// 4. Add the base roles (users.base_roles, [default] unless configured) for non-system admins if missing,
// or remove them and the default role when the user holds a role in place of them
func (m *UserMutator) mutateRoles(user *v1.User) {
	switch {
	case user.IsSystemAdmin() && len(user.Spec.Roles) > 1:
		user.Spec.Roles = []v1.UserRole{v1.SystemAdminRole}
	default:
		roleSet := sets.NewSet()
		newRoles := make([]v1.UserRole, 0, len(user.Spec.Roles))
		for i, r := range user.Spec.Roles {
			if roleSet.Has(string(r)) || r == v1.WorkspaceAdminRole || r == v1.ImportantUserRole {
				continue
			}
			newRoles = append(newRoles, user.Spec.Roles[i])
			roleSet.Insert(string(r))
		}
		if len(newRoles) != len(user.Spec.Roles) {
			user.Spec.Roles = newRoles
		}
	}
	if !user.IsSystemAdmin() {
		user.Spec.Roles = append(user.Spec.Roles, commonuser.MissingBaseRoles(user.Spec.Roles)...)
		user.Spec.Roles = commonuser.WithoutReplacedRoles(user.Spec.Roles)
	}
}

// mutateWorkspace removes duplicate and non-existent workspaces from the user's workspace list.
// A workspace is removed only when its lookup returns NotFound; any other lookup error keeps it.
func (m *UserMutator) mutateWorkspace(ctx context.Context, user *v1.User) {
	workspaceSet := sets.NewSet()
	currentWorkspaces := commonuser.GetWorkspace(user)
	var workspaces []string
	for _, w := range currentWorkspaces {
		if workspaceSet.Has(w) {
			continue
		}
		workspaceSet.Insert(w)
		if m.isWorkspaceMissing(ctx, user.Name, w) {
			klog.Infof("remove the non-existent workspace %s from user %s", w, user.Name)
			continue
		}
		workspaces = append(workspaces, w)
	}

	// adds default workspaces to users' workspace lists, unless the deployment keeps a new user out
	// of them until an administrator adds the user (users.join_default_workspaces).
	if !commonconfig.IsUserJoinDefaultWorkspaces() {
		if !slices.Equal(currentWorkspaces, workspaces) {
			commonuser.AssignWorkspace(user, workspaces...)
		}
		return
	}
	workspaceList := &v1.WorkspaceList{}
	err := m.List(ctx, workspaceList)
	if err != nil {
		return
	}
	for _, w := range workspaceList.Items {
		if !w.Spec.IsDefault {
			continue
		}
		if sliceutil.Contains(workspaces, w.Name) {
			continue
		}
		workspaces = append(workspaces, w.Name)
	}
	if !slices.Equal(currentWorkspaces, workspaces) {
		commonuser.AssignWorkspace(user, workspaces...)
	}
}

// mutateManagedWorkspaces filters and validates managed workspaces for a user.
// It removes duplicates, checks access rights if required, and ensures workspaces exist.
func (m *UserMutator) mutateManagedWorkspaces(ctx context.Context, user *v1.User, isCheckAccessRight bool) {
	workspaceSet := sets.NewSet()
	allWorkspaces := commonuser.GetManagedWorkspace(user)
	validWorkspaces := make([]string, 0, len(allWorkspaces))
	for _, w := range allWorkspaces {
		if workspaceSet.Has(w) {
			continue
		}
		workspaceSet.Insert(w)
		if isCheckAccessRight && !commonuser.HasWorkspaceRight(user, w) {
			continue
		}
		if m.isWorkspaceMissing(ctx, user.Name, w) {
			klog.Infof("remove the non-existent managed workspace %s from user %s", w, user.Name)
			continue
		}
		validWorkspaces = append(validWorkspaces, w)
	}
	commonuser.AssignManagedWorkspace(user, validWorkspaces...)
}

// isWorkspaceMissing reports whether the workspace is confirmed not to exist. The cached lookup must
// return NotFound and, when a live reader is set, so must a read that bypasses the cache: the cache of
// this process can trail a workspace that was just stored. A lookup that fails any other way does not
// confirm anything, so the workspace is kept.
func (m *UserMutator) isWorkspaceMissing(ctx context.Context, userName, workspaceName string) bool {
	readers := []client.Reader{m.Client}
	if m.apiReader != nil {
		readers = append(readers, m.apiReader)
	}
	for _, reader := range readers {
		_, err := getWorkspace(ctx, reader, workspaceName)
		if err == nil {
			return false
		}
		if !apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to get workspace, keep it for user", "user", userName, "workspace", workspaceName)
			return false
		}
	}
	return true
}

// UserValidator validates User resources on create and update operations.
type UserValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates user resources on create, update, and delete operations.
func (v *UserValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	var err error
	obj := &v1.User{}
	if err = v.decoder.Decode(req, obj); err != nil {
		return handleError(v1.UserKind, err)
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}

	switch req.Operation {
	case admissionv1.Create:
		err = v.validateOnCreation(ctx, obj)
	case admissionv1.Update:
		oldObj := &v1.User{}
		if err = v.decoder.DecodeRaw(req.OldObject, oldObj); err == nil {
			err = v.validateOnUpdate(ctx, obj, oldObj)
		}
	default:
	}
	if err != nil {
		return handleError(v1.UserKind, err)
	}
	return admission.Allowed("")
}

// validateOnCreation validates user metadata and spec on creation.
func (v *UserValidator) validateOnCreation(ctx context.Context, user *v1.User) error {
	if err := v.validateMetadata(user); err != nil {
		return err
	}
	if err := v.validateCommon(ctx, user); err != nil {
		return err
	}
	return nil
}

// validateOnUpdate validates immutable fields and common spec on update.
func (v *UserValidator) validateOnUpdate(ctx context.Context, newUser, oldUser *v1.User) error {
	if err := v.validateImmutableFields(newUser, oldUser); err != nil {
		return err
	}
	if err := v.validateCommon(ctx, newUser); err != nil {
		return err
	}
	if err := v.validateAccessRemoved(newUser, oldUser); err != nil {
		return err
	}
	return nil
}

// validateCommon validates required parameters and role references.
func (v *UserValidator) validateCommon(ctx context.Context, user *v1.User) error {
	if err := v.validateRequiredParams(user); err != nil {
		return err
	}
	if err := v.validateRoles(ctx, user); err != nil {
		return err
	}
	return nil
}

// validateMetadata ensures username is not a reserved word like "self" or "system".
func (v *UserValidator) validateMetadata(user *v1.User) error {
	// "self"/"system" is reserved word
	if user.Name == common.UserSelf || user.Name == common.UserSystem {
		return commonerrors.NewForbidden(
			fmt.Sprintf("%s is a system reserved word that cannot be used", user.Name))
	}
	return nil
}

// validateImmutableFields rejects a type change, and a rename of a default user.
func (v *UserValidator) validateImmutableFields(newUser, oldUser *v1.User) error {
	if newUser.Spec.Type != oldUser.Spec.Type {
		return field.Forbidden(field.NewPath("spec").Key("type"), "immutable")
	}
	if newUser.Spec.Type == v1.DefaultUserType && v1.GetUserName(newUser) != v1.GetUserName(oldUser) {
		return field.Forbidden(field.NewPath("user").Key("name"), "immutable")
	}
	return nil
}

// validateRequiredParams ensures user type and roles are not empty.
func (v *UserValidator) validateRequiredParams(user *v1.User) error {
	var errs []error
	if user.Spec.Type != v1.DefaultUserType && user.Spec.Type != v1.SSOUserType {
		errs = append(errs, fmt.Errorf("the user's type is not supported"))
	}
	if len(user.Spec.Roles) == 0 {
		errs = append(errs, fmt.Errorf("the user's roles is empty"))
	}
	// External mode stores no password: the identity service holds it.
	if commonconfig.GetAuthMode() != commonconfig.AuthModeExternal &&
		user.Spec.Type == v1.DefaultUserType && user.Spec.Password == "" {
		errs = append(errs, fmt.Errorf("the user's password is empty"))
	}
	if err := utilerrors.NewAggregate(errs); err != nil {
		return err
	}
	return nil
}

// validateRoles ensures all referenced roles exist.
func (v *UserValidator) validateRoles(ctx context.Context, user *v1.User) error {
	for _, r := range user.Spec.Roles {
		role := &v1.Role{}
		err := v.Get(ctx, client.ObjectKey{Name: string(r)}, role)
		if err != nil {
			return err
		}
	}
	return nil
}

// validateAccessRemoved ensures that a user's management permissions are removed before revoking their access to a workspace.
// Returns an error if the user still manages a workspace that they no longer have access to.
func (v *UserValidator) validateAccessRemoved(newUser, oldUser *v1.User) error {
	newUserAccessibleSet := sets.NewSetByKeys(commonuser.GetWorkspace(newUser)...)
	newUserManagedSet := sets.NewSetByKeys(commonuser.GetManagedWorkspace(newUser)...)
	oldUserAccessibleList := commonuser.GetWorkspace(oldUser)
	for _, w := range oldUserAccessibleList {
		if !newUserAccessibleSet.Has(w) && newUserManagedSet.Has(w) {
			return commonerrors.NewForbidden(fmt.Sprintf("Please remove the user's workspace(%s) management first.", w))
		}
	}
	return nil
}

// getUser retrieves the requested information.
func getUser(ctx context.Context, cli client.Client, userId string) (*v1.User, error) {
	if userId == "" {
		return nil, fmt.Errorf("userId is empty")
	}
	user := &v1.User{}
	if err := cli.Get(ctx, client.ObjectKey{Name: userId}, user); err != nil {
		return nil, err
	}
	return user, nil
}

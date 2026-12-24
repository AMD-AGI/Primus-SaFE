/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"errors"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// defaultRole builds the default role object referenced by users.
func defaultRole() *v1.Role {
	return &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: string(v1.DefaultRole)}}
}

// validUser builds a default-type user with a password and default role.
func validUser(name string) *v1.User {
	return &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.UserSpec{
			Type:     v1.DefaultUserType,
			Password: "cHdk",
			Roles:    []v1.UserRole{v1.DefaultRole},
		},
	}
}

// TestUserMutateMetadata verifies default type and id label.
func TestUserMutateMetadata(t *testing.T) {
	m := &UserMutator{}
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}}
	m.mutateMetadata(user)
	assert.Equal(t, user.Spec.Type, v1.DefaultUserType)
	assert.Equal(t, v1.GetLabel(user, v1.UserIdLabel), "u1")
}

// TestUserMutateLabels verifies type label and md5 label removal.
func TestUserMutateLabels(t *testing.T) {
	m := &UserMutator{}
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}, Spec: v1.UserSpec{Type: v1.DefaultUserType}}
	m.mutateLabels(user)
	assert.Equal(t, v1.GetLabel(user, v1.UserTypeLabel), string(v1.DefaultUserType))
}

// TestUserMutateRoles verifies role normalization logic.
func TestUserMutateRoles(t *testing.T) {
	m := &UserMutator{}
	admin := &v1.User{Spec: v1.UserSpec{Roles: []v1.UserRole{v1.SystemAdminRole, v1.DefaultRole}}}
	m.mutateRoles(admin)
	assert.Equal(t, len(admin.Spec.Roles), 1)

	normal := &v1.User{Spec: v1.UserSpec{Roles: []v1.UserRole{v1.WorkspaceAdminRole}}}
	m.mutateRoles(normal)
	assert.Assert(t, v1.IsContainRole(normal.Spec.Roles, v1.DefaultRole))
}

// TestUserMutateWorkspace verifies workspace dedup and default assignment.
func TestUserMutateWorkspace(t *testing.T) {
	scheme := newScheme(t)
	defaultWs := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-default"},
		Spec:       v1.WorkspaceSpec{IsDefault: true},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultWs).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	m.mutateWorkspace(context.Background(), user)
	assert.Assert(t, commonuser.HasWorkspaceRight(user, "ws-default"))
}

// TestUserMutateManagedWorkspaces verifies managed workspace filtering.
func TestUserMutateManagedWorkspaces(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	commonuser.AssignWorkspace(user, "ws1")
	commonuser.AssignManagedWorkspace(user, "ws1")
	m.mutateManagedWorkspaces(context.Background(), user, true)
	assert.Assert(t, commonuser.HasWorkspaceManagedRight(user, "ws1"))
}

// TestUserMutateOnCreation verifies the full create mutation path.
func TestUserMutateOnCreation(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	m.mutateOnCreation(context.Background(), user)
	assert.Equal(t, v1.GetLabel(user, v1.UserIdLabel), "u1")
}

// TestUserMutateOnUpdate verifies the update mutation path.
func TestUserMutateOnUpdate(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	m.mutateOnUpdate(context.Background(), user.DeepCopy(), user)
	assert.Equal(t, v1.GetLabel(user, v1.UserTypeLabel), string(v1.DefaultUserType))
}

// TestUserMutatorHandle verifies the user mutator admission handler.
func TestUserMutatorHandle(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	m := &UserMutator{Client: k8sClient, decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, validUser("u1"), nil))
	assert.Assert(t, resp.Allowed)

	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Update, validUser("u1"), nil))
	assert.Assert(t, resp.Allowed)

	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Delete, validUser("u1"), nil))
	assert.Assert(t, resp.Allowed)
}

// TestUserValidateMetadata verifies reserved username rejection.
func TestUserValidateMetadata(t *testing.T) {
	v := &UserValidator{}
	assert.NilError(t, v.validateMetadata(&v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}}))
	assert.Assert(t, v.validateMetadata(&v1.User{ObjectMeta: metav1.ObjectMeta{Name: common.UserSelf}}) != nil)
}

// TestUserValidateRequiredParams verifies required parameter validation.
func TestUserValidateRequiredParams(t *testing.T) {
	v := &UserValidator{}
	assert.NilError(t, v.validateRequiredParams(validUser("u1")))
	assert.Assert(t, v.validateRequiredParams(&v1.User{Spec: v1.UserSpec{Type: "bad"}}) != nil)
	noPassword := &v1.User{Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.DefaultRole}}}
	assert.Assert(t, v.validateRequiredParams(noPassword) != nil)
	commonconfig.SetValue("auth.mode", "external")
	t.Cleanup(func() { commonconfig.UnsetValue("auth.mode") })
	assert.NilError(t, v.validateRequiredParams(noPassword))
}

// TestUserValidateImmutableFields verifies type/name immutability.
func TestUserValidateImmutableFields(t *testing.T) {
	v := &UserValidator{}
	oldUser := validUser("u1")
	assert.NilError(t, v.validateImmutableFields(validUser("u1"), oldUser))

	changed := validUser("u1")
	changed.Spec.Type = v1.SSOUserType
	assert.Assert(t, v.validateImmutableFields(changed, oldUser) != nil)

	sso := validUser("u1")
	sso.Spec.Type = v1.SSOUserType
	assert.Assert(t, v.validateImmutableFields(validUser("u1"), sso) != nil)
	commonconfig.SetValue("auth.mode", "external")
	t.Cleanup(func() { commonconfig.UnsetValue("auth.mode") })
	assert.Assert(t, v.validateImmutableFields(validUser("u1"), sso) != nil, "the type is immutable in external mode too")
}

// TestUserValidateRoles verifies referenced roles existence.
func TestUserValidateRoles(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	withRole := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(defaultRole()).Build()}
	assert.NilError(t, withRole.validateRoles(ctx, validUser("u1")))

	noRole := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	assert.Assert(t, noRole.validateRoles(ctx, validUser("u1")) != nil)
}

// TestUserValidateAccessRemoved verifies managed-before-access removal rule.
func TestUserValidateAccessRemoved(t *testing.T) {
	v := &UserValidator{}
	oldUser := validUser("u1")
	commonuser.AssignWorkspace(oldUser, "ws1")

	newUser := validUser("u1")
	commonuser.AssignManagedWorkspace(newUser, "ws1")
	assert.Assert(t, v.validateAccessRemoved(newUser, oldUser) != nil)

	clean := validUser("u1")
	assert.NilError(t, v.validateAccessRemoved(clean, validUser("u1")))
}

// TestGetUser verifies user retrieval helper.
func TestGetUser(t *testing.T) {
	scheme := newScheme(t)
	ctx := context.Background()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(validUser("u1")).Build()

	_, err := getUser(ctx, k8sClient, "")
	assert.Assert(t, err != nil)

	got, err := getUser(ctx, k8sClient, "u1")
	assert.NilError(t, err)
	assert.Assert(t, got != nil)
}

// TestUserValidatorHandle verifies the user validator admission handler.
func TestUserValidatorHandle(t *testing.T) {
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultRole()).Build()
	v := &UserValidator{Client: k8sClient, decoder: newDecoder(t)}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, validUser("u1"), nil))
	assert.Assert(t, resp.Allowed)

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, validUser("u1"), validUser("u1")))
	assert.Assert(t, resp.Allowed)
}

// --- merged from user2_test.go ---

// TestUserMutateLabelsWithEmailName covers email/name md5 label assignment.
func TestUserMutateLabelsWithEmailName(t *testing.T) {
	m := &UserMutator{}
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u1"}, Spec: v1.UserSpec{Type: v1.DefaultUserType}}
	v1.SetAnnotation(user, v1.UserEmailAnnotation, "a@b.com")
	v1.SetAnnotation(user, v1.UserNameAnnotation, "alice")
	m.mutateLabels(user)
	assert.Assert(t, v1.GetLabel(user, v1.UserEmailMd5Label) != "")
	assert.Assert(t, v1.GetLabel(user, v1.UserNameMd5Label) != "")
}

// TestUserMutateWorkspaceDedup covers workspace dedup and non-existent removal.
func TestUserMutateWorkspaceDedup(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	commonuser.AssignWorkspace(user, "ws1", "ws1", "missing")
	m.mutateWorkspace(context.Background(), user)
	assert.Assert(t, commonuser.HasWorkspaceRight(user, "ws1"))
	assert.Assert(t, !commonuser.HasWorkspaceRight(user, "missing"))
}

// TestUserMutateWorkspaceKeepsOnLookupError keeps a workspace whose lookup fails with an error other than NotFound.
func TestUserMutateWorkspaceKeepsOnLookupError(t *testing.T) {
	scheme := newScheme(t)
	cpu := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "global-cpu"}}
	burst := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "crusoe-amd-burst"}, Spec: v1.WorkspaceSpec{IsDefault: true}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cpu, burst).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "global-cpu" {
					return errors.New("transient lookup failure")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	commonuser.AssignWorkspace(user, "global-cpu", "crusoe-amd-burst")
	m.mutateWorkspace(context.Background(), user)
	assert.DeepEqual(t, commonuser.GetWorkspace(user), []string{"global-cpu", "crusoe-amd-burst"})
}

// TestUserMutateWorkspaceRemoveAndAdd removes a missing workspace even when a default one is added in its place.
func TestUserMutateWorkspaceRemoveAndAdd(t *testing.T) {
	scheme := newScheme(t)
	defaultWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-default"}, Spec: v1.WorkspaceSpec{IsDefault: true}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultWs).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	commonuser.AssignWorkspace(user, "missing")
	m.mutateWorkspace(context.Background(), user)
	assert.DeepEqual(t, commonuser.GetWorkspace(user), []string{"ws-default"})
}

// TestUserMutateWorkspaceConfirmsMissingWithLiveRead keeps a workspace the cache does not know yet but the
// live read finds, and removes one that neither finds, in the access list and in the managed list.
func TestUserMutateWorkspaceConfirmsMissingWithLiveRead(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	stored := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-new"}}
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()
	cache := fake.NewClientBuilder().WithScheme(scheme).Build()

	user := validUser("u1")
	commonuser.AssignWorkspace(user, "ws-new", "missing")
	commonuser.AssignManagedWorkspace(user, "ws-new", "missing")
	m := &UserMutator{Client: cache, apiReader: live}
	m.mutateWorkspace(ctx, user)
	m.mutateManagedWorkspaces(ctx, user, false)
	assert.DeepEqual(t, commonuser.GetWorkspace(user), []string{"ws-new"})
	assert.DeepEqual(t, commonuser.GetManagedWorkspace(user), []string{"ws-new"})
}

// TestUserMutateManagedWorkspacesKeepsOnLookupError keeps a managed workspace whose lookup fails with an
// error other than NotFound.
func TestUserMutateManagedWorkspacesKeepsOnLookupError(t *testing.T) {
	cli := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("transient lookup failure")
			},
		}).Build()
	user := validUser("u1")
	commonuser.AssignManagedWorkspace(user, "ws1")
	(&UserMutator{Client: cli}).mutateManagedWorkspaces(context.Background(), user, false)
	assert.DeepEqual(t, commonuser.GetManagedWorkspace(user), []string{"ws1"})
}

// TestUserMutateManagedWorkspacesNoRight covers managed workspace access filtering.
func TestUserMutateManagedWorkspacesNoRight(t *testing.T) {
	scheme := newScheme(t)
	ws := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ws).Build()
	m := &UserMutator{Client: k8sClient}
	user := validUser("u1")
	commonuser.AssignManagedWorkspace(user, "ws1")
	// user has no access right to ws1, so managed should be filtered out
	m.mutateManagedWorkspaces(context.Background(), user, true)
	assert.Assert(t, !commonuser.HasWorkspaceManagedRight(user, "ws1"))
}

// TestUserValidateImmutableNameChange covers default-user name immutability branch.
func TestUserValidateImmutableNameChange(t *testing.T) {
	v := &UserValidator{}
	oldUser := validUser("u1")
	v1.SetAnnotation(oldUser, v1.UserNameAnnotation, "alice")
	newUser := validUser("u1")
	v1.SetAnnotation(newUser, v1.UserNameAnnotation, "bob")
	assert.Assert(t, v.validateImmutableFields(newUser, oldUser) != nil)
}

// TestUserMutatorHandleDecodeError covers the user mutator decode-error branch.
func TestUserMutatorHandleDecodeError(t *testing.T) {
	scheme := newScheme(t)
	m := &UserMutator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// TestUserValidatorHandleDecodeError covers the user validator decode-error branch.
func TestUserValidatorHandleDecodeError(t *testing.T) {
	scheme := newScheme(t)
	v := &UserValidator{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), decoder: newDecoder(t)}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, nil, nil))
	assert.Assert(t, !resp.Allowed)
}

// The important user role is never kept in a user's roles.
func TestUserMutateRolesDropsImportantUserRole(t *testing.T) {
	m := &UserMutator{}
	user := validUser("u1")
	user.Spec.Roles = []v1.UserRole{v1.DefaultRole, v1.ImportantUserRole}
	m.mutateRoles(user)
	assert.Assert(t, !v1.IsContainRole(user.Spec.Roles, v1.ImportantUserRole))
}

// An update that removes a workspace from the stored workspaces removes the user as an important
// user of it, and keeps the marks of the workspaces the user reaches otherwise.
func TestUserMutateOnUpdateClearsRemovedImportantWorkspaces(t *testing.T) {
	var objs []client.Object
	for _, name := range []string{"ws-a", "ws-b", "ws-team"} {
		objs = append(objs, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	m := &UserMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()}
	oldUser := validUser("u1")
	commonuser.AssignWorkspace(oldUser, "ws-a", "ws-b")
	commonuser.AssignImportantWorkspace(oldUser, "ws-a", "ws-b", "ws-team")
	user := oldUser.DeepCopy()
	commonuser.RemoveWorkspace(user, "ws-a")
	m.mutateOnUpdate(context.Background(), oldUser, user)
	assert.DeepEqual(t, commonuser.GetImportantWorkspace(user), []string{"ws-b", "ws-team"})
}

// TestUserCreatedWithoutRolesIsAdmitted verifies that a record created with only its type and identity
// annotations, as a SCIM create writes it, gets its labels and base roles and passes validation in external mode.
func TestUserCreatedWithoutRolesIsAdmitted(t *testing.T) {
	commonconfig.SetValue("auth.mode", "external")
	t.Cleanup(func() { commonconfig.UnsetValue("auth.mode") })
	scheme := newScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultRole()).Build()
	m := &UserMutator{Client: k8sClient}
	v := &UserValidator{Client: k8sClient}
	for _, userType := range []v1.UserType{v1.SSOUserType, v1.DefaultUserType} {
		user := &v1.User{
			ObjectMeta: metav1.ObjectMeta{Name: "u-" + string(userType), Annotations: map[string]string{
				v1.UserNameAnnotation:  "Byron, Ada",
				v1.UserEmailAnnotation: "ada.byron@example.com",
			}},
			Spec: v1.UserSpec{Type: userType},
		}
		m.mutateOnCreation(context.Background(), user)
		assert.Equal(t, v1.GetLabel(user, v1.UserIdLabel), user.Name)
		assert.Equal(t, v1.GetLabel(user, v1.UserTypeLabel), string(userType))
		assert.Assert(t, v1.GetLabel(user, v1.UserEmailMd5Label) != "")
		assert.Assert(t, v1.GetLabel(user, v1.UserNameMd5Label) != "")
		assert.DeepEqual(t, user.Spec.Roles, []v1.UserRole{v1.DefaultRole})
		assert.NilError(t, v.validateOnCreation(context.Background(), user))
	}
}

// The isolated user role takes the place of the default role on every write of a user, and the default role comes back
// when it is removed.
func TestUserMutateRolesIsolatedUser(t *testing.T) {
	m := &UserMutator{}
	user := validUser("u1")
	user.Spec.Roles = []v1.UserRole{v1.DefaultRole, v1.IsolatedUserRole}
	m.mutateRoles(user)
	assert.DeepEqual(t, user.Spec.Roles, []v1.UserRole{v1.IsolatedUserRole})
	m.mutateRoles(user)
	assert.DeepEqual(t, user.Spec.Roles, []v1.UserRole{v1.IsolatedUserRole})
	user.Spec.Roles = []v1.UserRole{"long-runtime"}
	m.mutateRoles(user)
	assert.DeepEqual(t, user.Spec.Roles, []v1.UserRole{"long-runtime", v1.DefaultRole})

	// As the base role it takes the place of the default role on the first write.
	setUsersConfig(t, "isolated-user", "unset")
	m.mutateRoles(user)
	assert.DeepEqual(t, user.Spec.Roles, []v1.UserRole{"long-runtime", v1.IsolatedUserRole})
}

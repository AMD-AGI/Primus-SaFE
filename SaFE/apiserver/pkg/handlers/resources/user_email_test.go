/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// emailAuthHandler seeds the built-in chart roles and the given users.
func emailAuthHandler(t *testing.T, users ...*v1.User) *Handler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	objs := append([]client.Object{}, authtest.ChartRoles(t)...)
	for _, u := range users {
		objs = append(objs, u)
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}}
}

func emailAuthCtx(userId string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPatch, "/", nil)
	c.Set(common.UserId, userId)
	return c
}

// Changing an e-mail needs a system administrator. The user may still change their own password
// and avatar. A read-only administrator is refused.
func TestAuthUserUpdateEmailNeedsSystemAdmin(t *testing.T) {
	alice := withEmail(genUserFixture("alice", []v1.UserRole{v1.DefaultRole}, nil, nil))
	bob := withEmail(genUserFixture("bob", []v1.UserRole{v1.DefaultRole}, nil, nil))
	admin := withEmail(genUserFixture("admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil))
	readonly := withEmail(genUserFixture("reader", []v1.UserRole{v1.SystemAdminReadonlyRole}, nil, nil))
	h := emailAuthHandler(t, alice, bob, admin, readonly)

	newMail := "taken@example.com"
	same := "alice@example.com"
	avatar := "http://new-avatar"
	password := "NewPassword1!"

	changed, err := h.authUserUpdate(emailAuthCtx("alice"), alice, &view.PatchUserRequest{Email: &newMail})
	require.True(t, commonerrors.IsForbidden(err), "the owner changing their own e-mail: %v", err)
	require.False(t, changed)

	changed, err = h.authUserUpdate(emailAuthCtx("bob"), alice, &view.PatchUserRequest{Email: &newMail})
	require.True(t, commonerrors.IsForbidden(err), "another user: %v", err)
	require.False(t, changed)

	changed, err = h.authUserUpdate(emailAuthCtx("reader"), alice, &view.PatchUserRequest{Email: &newMail})
	require.True(t, commonerrors.IsForbidden(err), "a read-only administrator: %v", err)
	require.False(t, changed)

	changed, err = h.authUserUpdate(emailAuthCtx("admin"), alice, &view.PatchUserRequest{Email: &newMail})
	require.NoError(t, err)
	require.True(t, changed)

	changed, err = h.authUserUpdate(emailAuthCtx("alice"), alice, &view.PatchUserRequest{Email: &same})
	require.NoError(t, err)
	require.False(t, changed, "the same address is not a change")

	changed, err = h.authUserUpdate(emailAuthCtx("alice"), alice, &view.PatchUserRequest{AvatarUrl: &avatar})
	require.NoError(t, err)
	require.True(t, changed, "the owner may still change their avatar")

	alice.Spec.Password = ""
	changed, err = h.authUserUpdate(emailAuthCtx("alice"), alice, &view.PatchUserRequest{Password: &password})
	require.NoError(t, err)
	require.True(t, changed, "the owner may still change their password")
}

// A PATCH that sets another user's e-mail is applied only when the caller is a system administrator.
func TestPatchUserEmailNeedsSystemAdmin(t *testing.T) {
	alice := withEmail(genUserFixture("alice", []v1.UserRole{v1.DefaultRole}, nil, nil))
	admin := withEmail(genUserFixture("admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil))
	h := emailAuthHandler(t, alice, admin)

	body := []byte(`{"email":"taken@example.com"}`)
	patch := func(caller, target string) *httptest.ResponseRecorder {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPatch, "/", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, caller)
		c.Set(common.Name, target)
		h.PatchUser(c)
		return rsp
	}

	require.Equal(t, http.StatusForbidden, patch("alice", "alice").Code)
	require.Equal(t, http.StatusOK, patch("admin", "alice").Code)

	stored := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice"}}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "alice"}, stored))
	require.Equal(t, "taken@example.com", v1.GetUserEmail(stored))
}

// An e-mail that matches the user is dropped from the patch, so a conflict retry of an avatar
// change cannot restore an address an administrator has replaced.
func TestDropUnchangedEmail(t *testing.T) {
	alice := withEmail(genUserFixture("alice", []v1.UserRole{v1.DefaultRole}, nil, nil))
	same := "alice@example.com"
	avatar := "http://new-avatar"
	req := &view.PatchUserRequest{Email: &same, AvatarUrl: &avatar}
	dropUnchangedEmail(alice, req)
	require.Nil(t, req.Email)
	require.Equal(t, avatar, *req.AvatarUrl)

	newMail := "taken@example.com"
	req = &view.PatchUserRequest{Email: &newMail}
	dropUnchangedEmail(alice, req)
	require.Equal(t, newMail, *req.Email)

	// After an administrator changed the address, a patch that still carries the old one must not
	// write it back when the field was cleared as unchanged against the earlier user.
	v1.SetAnnotation(alice, v1.UserEmailAnnotation, "admin-set@example.com")
	req = &view.PatchUserRequest{Email: nil, AvatarUrl: &avatar}
	applyUserPatch(alice, req)
	require.Equal(t, "admin-set@example.com", v1.GetUserEmail(alice))
	require.Equal(t, avatar, v1.GetUserAvatarUrl(alice))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scim

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// strictDecoding refuses unknown JSON fields in bound bodies for the test, as the apiserver does.
func strictDecoding(t *testing.T) {
	t.Helper()
	binding.EnableDecoderDisallowUnknownFields = true
	t.Cleanup(func() { binding.EnableDecoderDisallowUnknownFields = false })
}

func scimUserRecord(t *testing.T, cli client.Client, id string) *v1.User {
	t.Helper()
	user := &v1.User{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Name: id}, user))
	return user
}

// A create stores the id, name, e-mail, preferred name and type of a SCIM User and answers 201 with the
// record. Attributes of the User schema that are not stored are accepted.
func TestSCIMCreateUser(t *testing.T) {
	strictDecoding(t)
	engine, cli := scimEngine(t)
	post := func(body string) int {
		return scimDo(engine, http.MethodPost, "/scim/v2/Users", body, "secret").Code
	}

	full := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":"u-sso","externalId":"u-sso",` +
		`"userName":"Ada.Byron@example.com","displayName":"Byron, Ada","preferredName":"ada.byron","userType":"sso",` +
		`"active":true,"name":{"givenName":"Ada","familyName":"Byron"},"meta":{"resourceType":"User"},` +
		`"emails":[{"value":"second@example.com","type":"home"},{"value":"Ada.Byron@example.com","type":"work","primary":true}]}`
	rsp := scimDo(engine, http.MethodPost, "/scim/v2/Users", full, "secret")
	require.Equal(t, http.StatusCreated, rsp.Code, rsp.Body.String())
	require.Contains(t, rsp.Body.String(), `"id":"u-sso"`)
	require.Contains(t, rsp.Body.String(), `"displayName":"Byron, Ada"`)
	require.Contains(t, rsp.Body.String(), `"active":true`)
	user := scimUserRecord(t, cli, "u-sso")
	require.Equal(t, v1.SSOUserType, user.Spec.Type)
	require.Equal(t, "Byron, Ada", v1.GetUserName(user))
	require.Equal(t, "Ada.Byron@example.com", v1.GetUserEmail(user))
	require.Equal(t, "ada.byron", v1.GetAnnotation(user, v1.UserPreferredNameAnnotation))
	require.Equal(t, v1.UserNormal, user.Spec.RestrictedType)

	// No userType is sso. Without a primary e-mail the first one is taken; the name falls back to userName.
	require.Equal(t, http.StatusCreated, post(`{"id":"u-first","userName":"first","emails":[{"value":""},{"value":"a@example.com"},{"value":"b@example.com"}]}`))
	user = scimUserRecord(t, cli, "u-first")
	require.Equal(t, v1.SSOUserType, user.Spec.Type)
	require.Equal(t, "a@example.com", v1.GetUserEmail(user))
	require.Equal(t, "first", v1.GetUserName(user))

	// Without e-mails, a userName that is an address is the e-mail.
	require.Equal(t, http.StatusCreated, post(`{"id":"u-addr","userName":"c@example.com","displayName":"C"}`))
	require.Equal(t, "c@example.com", v1.GetUserEmail(scimUserRecord(t, cli, "u-addr")))

	// A username/password account has no e-mail unless one is sent.
	require.Equal(t, http.StatusCreated, post(`{"id":"u-local","userName":"ada","displayName":"ada","userType":"default"}`))
	user = scimUserRecord(t, cli, "u-local")
	require.Equal(t, v1.DefaultUserType, user.Spec.Type)
	require.Equal(t, "ada", v1.GetUserName(user))
	require.Equal(t, "", v1.GetUserEmail(user))

	// active=false creates the record deactivated.
	rsp = scimDo(engine, http.MethodPost, "/scim/v2/Users", `{"id":"u-off","userName":"off@example.com","active":false}`, "secret")
	require.Equal(t, http.StatusCreated, rsp.Code)
	require.Contains(t, rsp.Body.String(), `"active":false`)
	user = scimUserRecord(t, cli, "u-off")
	require.Equal(t, v1.UserFrozen, user.Spec.RestrictedType)
	require.Equal(t, v1.TrueStr, v1.GetAnnotation(user, identity.DeactivatedAnnotation))

	for _, body := range []string{
		`{`,
		`{"userName":"no-id@example.com"}`,
		`{"id":"Bad_ID","userName":"x@example.com"}`,
		`{"id":"u-type","userName":"x@example.com","userType":"admin"}`,
	} {
		require.Equal(t, http.StatusBadRequest, post(body), body)
	}
	require.Equal(t, http.StatusUnauthorized, scimDo(engine, http.MethodPost, "/scim/v2/Users", full, "wrong").Code)
}

// A create for an id that exists is 409 and leaves the record as it is, a deactivation included.
func TestSCIMCreateExistingUser(t *testing.T) {
	strictDecoding(t)
	existing := newSCIMRecord("u-1", "Old Name")
	existing.Spec.Type = v1.SSOUserType
	existing.Spec.RestrictedType = v1.UserFrozen
	v1.SetAnnotation(existing, identity.DeactivatedAnnotation, v1.TrueStr)
	engine, cli := scimEngine(t, existing)

	rsp := scimDo(engine, http.MethodPost, "/scim/v2/Users",
		`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":"u-1","userName":"new@example.com","displayName":"New Name","active":true}`, "secret")
	require.Equal(t, http.StatusConflict, rsp.Code)
	require.Contains(t, rsp.Body.String(), `"scimType":"uniqueness"`)
	user := scimUserRecord(t, cli, "u-1")
	require.Equal(t, "Old Name", v1.GetUserName(user))
	require.Equal(t, "", v1.GetUserEmail(user))
	require.Equal(t, v1.UserFrozen, user.Spec.RestrictedType)
	require.Equal(t, v1.TrueStr, v1.GetAnnotation(user, identity.DeactivatedAnnotation))
}

// A create with a reserved id is 400 and reaches no record. A create the API server refuses for another reason,
// a missing permission of the apiserver included, is 500.
func TestSCIMCreateReportsAPIErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	var createErr error
	creates := 0
	cli := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			creates++
			return createErr
		},
	})
	engine := gin.New()
	Mount(engine, &resources.Handler{Client: cli}, NewToken("secret"))

	for _, id := range []string{common.UserSelf, common.UserSystem} {
		rsp := scimDo(engine, http.MethodPost, "/scim/v2/Users", `{"id":"`+id+`","userName":"reserved@example.com"}`, "secret")
		require.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	}
	require.Zero(t, creates)

	for _, err := range []error{
		apierrors.NewForbidden(schema.GroupResource{Group: "amd.com", Resource: "users"}, "u-1", context.Canceled),
		apierrors.NewInternalError(context.Canceled),
	} {
		createErr = err
		rsp := scimDo(engine, http.MethodPost, "/scim/v2/Users", `{"id":"u-1","userName":"a@example.com"}`, "secret")
		require.Equal(t, http.StatusInternalServerError, rsp.Code, rsp.Body.String())
	}
	require.Equal(t, 2, creates)
}

// A displayName replace renames an SSO user and the new name is answered by the patch, a read and a list.
// A username/password user is not renamed, and a displayName that is not a non-empty string is refused.
func TestSCIMRenameUser(t *testing.T) {
	strictDecoding(t)
	sso := newSCIMRecord("u-sso", "Old Name")
	sso.Spec.Type = v1.SSOUserType
	local := newSCIMRecord("u-local", "ada")
	local.Spec.Type = v1.DefaultUserType
	engine, cli := scimEngine(t, sso, local)
	rename := func(id, value string) (int, string) {
		body := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"displayName","value":` + value + `}]}`
		rsp := scimDo(engine, http.MethodPatch, "/scim/v2/Users/"+id, body, "secret")
		return rsp.Code, rsp.Body.String()
	}

	code, body := rename("u-sso", `"New Name"`)
	require.Equal(t, http.StatusOK, code, body)
	require.Contains(t, body, `"displayName":"New Name"`)
	require.Equal(t, "New Name", v1.GetUserName(scimUserRecord(t, cli, "u-sso")))
	one := scimDo(engine, http.MethodGet, "/scim/v2/Users/u-sso", "", "secret")
	require.Contains(t, one.Body.String(), `"displayName":"New Name"`)
	list := scimDo(engine, http.MethodGet, "/scim/v2/Users", "", "secret")
	require.Contains(t, list.Body.String(), `"displayName":"New Name"`)

	code, body = rename("u-local", `"ada2"`)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Equal(t, "ada", v1.GetUserName(scimUserRecord(t, cli, "u-local")))

	for _, value := range []string{`""`, `"  "`, `5`, `null`, `["x"]`} {
		code, body = rename("u-sso", value)
		require.Equal(t, http.StatusBadRequest, code, value)
		require.Contains(t, body, "displayName must be a non-empty string", value)
	}
	require.Equal(t, "New Name", v1.GetUserName(scimUserRecord(t, cli, "u-sso")))

	code, _ = rename("missing", `"x"`)
	require.Equal(t, http.StatusNotFound, code)
}

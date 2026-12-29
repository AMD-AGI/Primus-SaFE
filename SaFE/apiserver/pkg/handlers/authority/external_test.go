/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const (
	extAudience     = "safe-apiserver"
	extUser         = "alice-id"
	extClientID     = "svc-safe"
	extClientSecret = "s3cret-for-the-introspection-endpoint"
)

// extEnv is a fake issuer (discovery + JWKS), a fake RFC 7662 introspection server and a
// fake cluster, wired to the external mode through configuration.
type extEnv struct {
	t        *testing.T
	issuer   *httptest.Server
	key      *ecdsa.PrivateKey
	reviewer *httptest.Server
	revMode  atomic.Value              // "ok" | "503"
	revUsers map[string]map[string]any // token -> the introspection answer for it
	cli      client.Client
	// denyUserPatch makes every patch of a user fail, as an admission webhook that is
	// down or refuses would.
	denyUserPatch atomic.Bool
	// userPatches counts the patches of users that reached the cluster, whether or not
	// the webhook let them through.
	userPatches atomic.Int64
}

// userWebhook stands in for the user admission webhook on the fake cluster. The type and
// the user name of a local account are immutable, the same rules as validateImmutableFields
// in the webhooks package.
func (e *extEnv) userWebhook() interceptor.Funcs {
	return interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if u, ok := obj.(*v1.User); ok {
				e.userPatches.Add(1)
				if e.denyUserPatch.Load() {
					return apierrors.NewBadRequest("admission webhook \"user.safe\" denied the request")
				}
				old := &v1.User{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(u), old); err == nil {
					if u.Spec.Type != old.Spec.Type {
						return apierrors.NewBadRequest("spec.type: Forbidden: immutable")
					}
					if u.Spec.Type == v1.DefaultUserType && v1.GetUserName(u) != v1.GetUserName(old) {
						return apierrors.NewBadRequest("user.name: Forbidden: immutable")
					}
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}
}

// clearAuthState removes auth configuration and the in-process authenticator state.
func clearAuthState() {
	viper.Set("auth.mode", nil)
	viper.Set("auth.authenticators", nil)
	viper.Set("auth.group_mappings", nil)
	viper.Set("auth.key_actors", nil)
	externalState.Store(nil)
	builtinKeyActorState.Store(nil)
}

// useBuiltinChain configures external mode with only the builtin authenticator.
func useBuiltinChain(t *testing.T, cli client.Client) {
	t.Helper()
	viper.Set("auth.mode", "external")
	viper.Set("auth.group_mappings", nil)
	viper.Set("auth.key_actors", nil)
	viper.Set("auth.authenticators", []map[string]any{{"type": "builtin"}})
	require.NoError(t, InitExternalAuth(cli))
	t.Cleanup(clearAuthState)
}

func newExtEnv(t *testing.T, mapping []map[string]any, builtin bool) *extEnv {
	t.Helper()
	// Most tests are not about the audience of an introspected answer, and theirs name none.
	return newExtEnvWith(t, mapping, builtin, map[string]any{"allow_missing_audience": true})
}

// newExtEnvWith adds introspectionExtra to the introspection authenticator's configuration.
func newExtEnvWith(t *testing.T, mapping []map[string]any, builtin bool, introspectionExtra map[string]any) *extEnv {
	t.Helper()
	e := &extEnv{t: t, revUsers: map[string]map[string]any{}}
	e.revMode.Store("ok")
	var err error
	e.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &e.key.PublicKey, KeyID: "k1", Algorithm: "ES256"}}})
	})
	e.issuer = httptest.NewServer(mux)
	t.Cleanup(e.issuer.Close)

	secretFile := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secretFile, []byte(extClientSecret+"\n"), 0o600))
	e.reviewer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.revMode.Load() == "503" {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if id, secret, ok := r.BasicAuth(); !ok || id != extClientID || secret != extClientSecret {
			http.Error(w, "who are you", http.StatusUnauthorized)
			return
		}
		require.NoError(t, r.ParseForm())
		answer := map[string]any{"active": false}
		if user, ok := e.revUsers[r.PostForm.Get("token")]; ok {
			answer = map[string]any{"active": true}
			for k, v := range user {
				answer[k] = v
			}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(e.reviewer.Close)

	introspection := map[string]any{
		"type": "introspection", "url": e.reviewer.URL, "client_id": extClientID, "client_secret_file": secretFile,
		"audience": extAudience, "cache_ttl": "50ms", "stale_if_error": "30m",
	}
	for k, v := range introspectionExtra {
		introspection[k] = v
	}
	chain := []map[string]any{
		{"type": "oidc", "issuer": e.issuer.URL, "audience": extAudience, "jwks_url": e.issuer.URL + "/jwks"},
		introspection,
	}
	if builtin {
		chain = append(chain, map[string]any{"type": "builtin"})
	}
	viper.Set("auth.mode", "external")
	viper.Set("auth.authenticators", chain)
	viper.Set("auth.group_mappings", mapping)
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	e.cli = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(e.userWebhook()).Build()
	require.NoError(t, InitExternalAuth(e.cli))
	t.Cleanup(clearAuthState)
	return e
}

func (e *extEnv) jwt(override map[string]any) string {
	now := time.Now()
	claims := map[string]any{
		"iss": e.issuer.URL, "sub": extUser, "aud": []string{extAudience}, "exp": now.Add(5 * time.Minute).Unix(),
		"iat": now.Unix(), "jti": "jti-1", "preferred_username": "alice", "email": "alice@example.com",
		"groups": []string{"platform-admins"},
	}
	for k, v := range override {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	sg, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: e.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), "k1"))
	require.NoError(e.t, err)
	raw, err := jwt.Signed(sg).Claims(claims).Serialize()
	require.NoError(e.t, err)
	return raw
}

func (e *extEnv) delegated(scope string) string {
	// act.client_id (and matching token client_id) is the verified client; act.sub alone is not.
	return e.jwt(map[string]any{
		"act":       map[string]any{"client_id": "svc-bot", "sub": "svc-bot"},
		"client_id": "svc-bot",
		"scope":     scope,
	})
}

func (e *extEnv) user(id string) *v1.User {
	u := &v1.User{}
	require.NoError(e.t, e.cli.Get(context.Background(), client.ObjectKey{Name: id}, u))
	return u
}

func extParse(t *testing.T, method, path, bearer string) (*gin.Context, error) {
	t.Helper()
	return extParseWith(t, method, path, bearer, nil)
}

func extParseWith(t *testing.T, method, path, bearer string, headers http.Header) (*gin.Context, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		c.Request.Header[k] = v
	}
	if bearer != "" {
		c.Request.Header.Set("Authorization", "Bearer "+bearer)
	}
	return c, ParseToken(c)
}

var adminMapping = []map[string]any{
	{"group": "platform-admins", "roles": []string{"system-admin"}},
	{"group": "team-a", "roles": []string{"workspace-admin"}, "workspaces": []string{"ws-a"}},
}

func TestBuiltinModeIsUnchanged(t *testing.T) {
	// Unset auth.mode is builtin, so the chain is not built.
	viper.Set("auth.mode", nil)
	viper.Set("auth.authenticators", nil)
	t.Cleanup(clearAuthState)
	require.NoError(t, InitExternalAuth(nil))
	require.Nil(t, externalState.Load())

	// External mode with an empty chain does not start.
	viper.Set("auth.mode", "external")
	require.Error(t, InitExternalAuth(nil))
	require.Nil(t, externalState.Load())

	// An unrecognised auth.mode is refused. It is not treated as external.
	viper.Set("auth.mode", "externl")
	err := InitExternalAuth(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be builtin or external")
	require.Nil(t, externalState.Load())

	// A builtin-only chain accepts a local session token.
	defer setupDefaultToken(t)()
	useBuiltinChain(t, nil)
	c, err := extParse(t, http.MethodGet, "/api/v1/users/self", generateTestToken(t, "u1", "name1"))
	require.NoError(t, err)
	require.Equal(t, "u1", c.GetString(common.UserId))

	// A JWT is not a local session, so the builtin entry rejects it.
	e := &extEnv{t: t}
	e.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	e.issuer = srv
	c, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(nil))
	require.Error(t, err)
	require.Empty(t, c.GetString(common.UserId))
}

func TestExternalModeRefusesAChainItCannotBuild(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	goodSecret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(goodSecret, []byte("x"), 0o600))
	t.Cleanup(clearAuthState)
	for name, chain := range map[string]any{
		"empty":                     nil,
		"unknown type":              []map[string]any{{"type": "ldap"}},
		"oidc no aud":               []map[string]any{{"type": "oidc", "issuer": "https://issuer.example.com"}},
		"introspection no url":      []map[string]any{{"type": "introspection", "client_id": "c", "client_secret_file": goodSecret, "audience": "a"}},
		"introspection no client":   []map[string]any{{"type": "introspection", "url": "https://x.example.com"}},
		"introspection no audience": []map[string]any{{"type": "introspection", "url": "https://x.example.com", "client_id": "c", "client_secret_file": goodSecret}},
		"unreadable secret file":    []map[string]any{{"type": "introspection", "url": "https://x.example.com", "client_id": "c", "audience": "a", "client_secret_file": goodSecret + ".missing"}},
		"bad duration":              []map[string]any{{"type": "introspection", "url": "https://x.example.com", "client_id": "c", "audience": "a", "client_secret_file": goodSecret, "cache_ttl": "soon"}},
		"the retired webhook":       []map[string]any{{"type": "webhook", "url": "https://x.example.com"}},
	} {
		t.Run(name, func(t *testing.T) {
			viper.Set("auth.mode", "external")
			viper.Set("auth.authenticators", chain)
			require.Error(t, InitExternalAuth(cli), "external mode must not silently start as something else")
		})
	}
}

func TestExternalJITCreatesAndRefreshesUser(t *testing.T) {
	e := newExtEnv(t, nil, false)
	c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(nil))
	require.NoError(t, err)
	require.Equal(t, extUser, c.GetString(common.UserId))
	require.Equal(t, "alice", c.GetString(common.UserName))
	require.Equal(t, UserTypeExternal, c.GetString(common.UserType))
	require.Empty(t, c.GetString(common.ActorClientId))

	u := e.user(extUser)
	require.Equal(t, v1.SSOUserType, u.Spec.Type)
	require.Equal(t, "alice", v1.GetUserName(u))
	require.Equal(t, "alice@example.com", v1.GetUserEmail(u))
	require.Empty(t, u.Spec.Roles, "roles are left to the admission webhook; nothing is written from groups")

	// The same user again: no second record, annotations follow the claims.
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"email": "alice@new.example.com"}))
	require.NoError(t, err)
	require.Equal(t, "alice@new.example.com", v1.GetUserEmail(e.user(extUser)))
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Len(t, list.Items, 1)
}

// TestExternalJITSetsPreferredName checks that the preferred name the identity states is recorded for
// a new SSO user, and filled for an existing one that has none, so the workload account can be stamped.
func TestExternalJITSetsPreferredName(t *testing.T) {
	e := newExtEnv(t, nil, false)
	_, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"preferred_username": "jihong.he@amd.com"}))
	require.NoError(t, err)
	require.Equal(t, "jihong.he@amd.com", v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))

	// A record created before this change has no preferred name; the next request fills it.
	u := e.user(extUser)
	patch := client.MergeFrom(u.DeepCopy())
	v1.RemoveAnnotation(u, v1.UserPreferredNameAnnotation)
	require.NoError(t, e.cli.Patch(context.Background(), u, patch))
	require.Empty(t, v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))

	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"preferred_username": "jihong.he@amd.com"}))
	require.NoError(t, err)
	require.Equal(t, "jihong.he@amd.com", v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))
}

// TestExternalPreferredNameIsNeverDerivedFromEmail checks that the preferred name is only the preferred_username
// the issuer reported, never the local part of an e-mail, and that an existing value is kept when a later
// identity has none.
func TestExternalPreferredNameIsNeverDerivedFromEmail(t *testing.T) {
	e := newExtEnv(t, nil, false)
	_, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{
		"preferred_username": "zhuang12", "email": "Zhen.Huang@amd.com",
	}))
	require.NoError(t, err)
	require.Equal(t, "zhuang12", v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))

	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{
		"preferred_username": nil, "email": "Zhen.Huang@amd.com",
	}))
	require.NoError(t, err)
	require.Equal(t, "zhuang12", v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))

	e2 := newExtEnvWith(t, nil, false, nil)
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", e2.jwt(map[string]any{"preferred_username": nil, "email": "Jihong.He@amd.com"}))
	require.NoError(t, err)
	require.Empty(t, v1.GetAnnotation(e2.user(extUser), v1.UserPreferredNameAnnotation))

	e3 := newExtEnvWith(t, nil, false, nil)
	e3.revUsers["ak-email"] = map[string]any{"sub": "jihong-id", "username": "Jihong.He@amd.com", "aud": extAudience}
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", "ak-email")
	require.NoError(t, err)
	require.Empty(t, v1.GetAnnotation(e3.user("jihong-id"), v1.UserPreferredNameAnnotation))

	e4 := newExtEnvWith(t, nil, false, nil)
	e4.revUsers["ak-default"] = map[string]any{"sub": "zhuang-id", "username": "zhuang12@amd.com", "user_type": "default", "aud": extAudience}
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", "ak-default")
	require.NoError(t, err)
	require.Empty(t, v1.GetAnnotation(e4.user("zhuang-id"), v1.UserPreferredNameAnnotation))
}

// TestExternalIntrospectionSetsPreferredName checks that the preferred name comes from the answer's
// preferred_username, the SSO login name, and never from username, which is the e-mail or display name.
func TestExternalIntrospectionSetsPreferredName(t *testing.T) {
	e := newExtEnvWith(t, nil, false, nil)
	e.revUsers["ak-ours"] = map[string]any{
		"sub": extUser, "username": "Zhen.Huang", "name": "Zhen Huang", "preferred_username": "zhuang12", "aud": extAudience,
	}
	_, err := extParse(t, http.MethodGet, "/api/v1/workloads", "ak-ours")
	require.NoError(t, err)
	require.Equal(t, "zhuang12", v1.GetAnnotation(e.user(extUser), v1.UserPreferredNameAnnotation))

	// An answer with no preferred_username records none, even though username is present.
	e2 := newExtEnvWith(t, nil, false, nil)
	e2.revUsers["ak-no-pref"] = map[string]any{"sub": extUser, "username": "Zhen.Huang", "aud": extAudience}
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", "ak-no-pref")
	require.NoError(t, err)
	require.Empty(t, v1.GetAnnotation(e2.user(extUser), v1.UserPreferredNameAnnotation))
}

// TestExternalLocalAccountIsDefault records a new username/password account as default.
// An existing sso record is not rewritten. A default record is never rewritten as sso.
func TestExternalLocalAccountIsDefault(t *testing.T) {
	e := newExtEnv(t, nil, false)
	e.revUsers["local"] = map[string]any{
		"sub": "local-id", "username": "local", "name": "Local", "email": "local@example.test", "user_type": "default",
	}
	_, err := extParse(t, http.MethodGet, "/apis/v1/users", "local")
	require.NoError(t, err)
	require.Equal(t, v1.DefaultUserType, e.user("local-id").Spec.Type)
	require.Equal(t, "Local", v1.GetUserName(e.user("local-id")))

	sso := &v1.User{}
	sso.Name = "old-id"
	sso.Spec.Type = v1.SSOUserType
	v1.SetAnnotation(sso, v1.UserNameAnnotation, "Old")
	require.NoError(t, e.cli.Create(context.Background(), sso))
	e.revUsers["old"] = map[string]any{"sub": "old-id", "username": "old", "name": "Old", "user_type": "default"}
	_, err = extParse(t, http.MethodGet, "/apis/v1/users", "old")
	require.NoError(t, err)
	require.Equal(t, v1.SSOUserType, e.user("old-id").Spec.Type)

	kept := &v1.User{}
	kept.Name = "kept-id"
	kept.Spec.Type = v1.DefaultUserType
	v1.SetAnnotation(kept, v1.UserNameAnnotation, "Kept")
	require.NoError(t, e.cli.Create(context.Background(), kept))
	e.revUsers["kept"] = map[string]any{"sub": "kept-id", "username": "kept", "name": "Renamed"}
	_, err = extParse(t, http.MethodGet, "/apis/v1/users", "kept")
	require.NoError(t, err)
	require.Equal(t, v1.DefaultUserType, e.user("kept-id").Spec.Type)
	require.Equal(t, "Kept", v1.GetUserName(e.user("kept-id")))
}

// TestExternalDefaultAccountPreferredName checks that a username/password account takes its preferred name
// only from the identity's preferred_username, which an administrator sets, and that an existing SSO record
// keeps its preferred name when an answer names a default account.
func TestExternalDefaultAccountPreferredName(t *testing.T) {
	e := newExtEnv(t, nil, false)
	e.revUsers["local"] = map[string]any{
		"sub": "local-id", "username": "local", "name": "Local", "email": "local@example.test", "user_type": "default",
		"preferred_username": "local-ntid",
	}
	_, err := extParse(t, http.MethodGet, "/apis/v1/users", "local")
	require.NoError(t, err)
	require.Equal(t, v1.DefaultUserType, e.user("local-id").Spec.Type)
	require.Equal(t, "local-ntid", v1.GetAnnotation(e.user("local-id"), v1.UserPreferredNameAnnotation))

	e.revUsers["bare"] = map[string]any{
		"sub": "bare-id", "username": "bare", "name": "Bare", "user_type": "default",
	}
	_, err = extParse(t, http.MethodGet, "/apis/v1/users", "bare")
	require.NoError(t, err)
	require.Empty(t, v1.GetAnnotation(e.user("bare-id"), v1.UserPreferredNameAnnotation), "the login name is not an NTID")

	sso := &v1.User{}
	sso.Name = "old-id"
	sso.Spec.Type = v1.SSOUserType
	v1.SetAnnotation(sso, v1.UserNameAnnotation, "Old")
	v1.SetAnnotation(sso, v1.UserPreferredNameAnnotation, "old-ntid@amd.com")
	require.NoError(t, e.cli.Create(context.Background(), sso))
	e.revUsers["old"] = map[string]any{"sub": "old-id", "username": "old", "name": "Old", "user_type": "default", "preferred_username": "old-other"}
	_, err = extParse(t, http.MethodGet, "/apis/v1/users", "old")
	require.NoError(t, err)
	require.Equal(t, "old-ntid@amd.com", v1.GetAnnotation(e.user("old-id"), v1.UserPreferredNameAnnotation))
}

// The identity provider names existing users by their SaFE user id, so a login can land
// on a local account (type default) whose stored name is not the provider's. The user
// webhook refuses a rename of a local account, and that used to turn into 401 on every
// request: the user could never sign in. Now the account is left as it is and the login
// goes through; an SSO user's display annotations still follow the claims, and a refresh
// that fails never fails the login.
func TestExternalExistingUsersAreNeverLockedOut(t *testing.T) {
	local := func(name, email string) *v1.User {
		return &v1.User{
			ObjectMeta: metav1.ObjectMeta{Name: extUser, Annotations: map[string]string{v1.UserNameAnnotation: name, v1.UserEmailAnnotation: email}},
			Spec:       v1.UserSpec{Type: v1.DefaultUserType, Password: "hashed", Roles: []v1.UserRole{v1.DefaultRole}},
		}
	}
	sso := func(name, email string) *v1.User {
		u := local(name, email)
		u.Spec.Type, u.Spec.Password = v1.SSOUserType, ""
		v1.SetAnnotation(u, v1.UserPreferredNameAnnotation, "alice")
		return u
	}
	for _, tt := range []struct {
		name         string
		existing     *v1.User
		claims       map[string]any // overrides of the JWT's claims
		denyPatch    bool
		wantType     v1.UserType
		wantName     string // the stored name afterwards
		wantEmail    string
		wantPassword string
		wantPatches  int64 // over the three requests
	}{
		// The scenario of the review: a local account whose name differs from the claims.
		// The record is not touched at all: no patch is even tried.
		{"local account, other preferred_username", local("alice-local", "alice@corp.example"), nil, false, v1.DefaultUserType, "alice-local", "alice@corp.example", "hashed", 0},
		{"local account, other name claim", local("alice-local", "alice@corp.example"), map[string]any{"name": "Alice Liddell"}, false, v1.DefaultUserType, "alice-local", "alice@corp.example", "hashed", 0},
		{"local account, same name", local("alice", "alice@example.com"), nil, false, v1.DefaultUserType, "alice", "alice@example.com", "hashed", 0},
		{"local account, no name stored", local("", ""), nil, false, v1.DefaultUserType, "", "", "hashed", 0},
		{"local account, email differs only", local("alice", "old@example.com"), nil, false, v1.DefaultUserType, "alice", "old@example.com", "hashed", 0},
		{"local account, the webhook is down", local("alice-local", "alice@corp.example"), nil, true, v1.DefaultUserType, "alice-local", "alice@corp.example", "hashed", 0},
		// An SSO user follows the claims: one patch, then the record is current.
		{"sso user, name and email change", sso("old-name", "old@example.com"), nil, false, v1.SSOUserType, "alice", "alice@example.com", "", 1},
		{"sso user, nothing changes", sso("alice", "alice@example.com"), nil, false, v1.SSOUserType, "alice", "alice@example.com", "", 0},
		// The refresh is best effort: it is tried again on the next request, and never fails one.
		{"sso user, the refresh is refused", sso("old-name", "old@example.com"), nil, true, v1.SSOUserType, "old-name", "old@example.com", "", 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newExtEnv(t, nil, false)
			require.NoError(t, e.cli.Create(context.Background(), tt.existing))
			e.denyUserPatch.Store(tt.denyPatch)
			// Every request, not just the first: the lock-out repeated on each of them.
			for i := 0; i < 3; i++ {
				c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(tt.claims))
				require.NoError(t, err, "request %d", i)
				require.Equal(t, extUser, c.GetString(common.UserId))
			}
			u := e.user(extUser)
			require.Equal(t, tt.wantType, u.Spec.Type, "an existing account is never converted")
			require.Equal(t, tt.wantName, v1.GetUserName(u))
			require.Equal(t, tt.wantEmail, v1.GetUserEmail(u))
			require.Equal(t, tt.wantPassword, u.Spec.Password)
			require.Equal(t, tt.existing.Spec.Roles, u.Spec.Roles)
			require.Equal(t, tt.wantPatches, e.userPatches.Load(), "patches of the user record")
			list := &v1.UserList{}
			require.NoError(t, e.cli.List(context.Background(), list))
			require.Len(t, list.Items, 1, "no second record")
		})
	}
}

func TestExternalRejectsAnIdThatIsNotAResourceName(t *testing.T) {
	e := newExtEnv(t, nil, false)
	_, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"sub": "Alice/../Admin"}))
	require.True(t, apierrors.IsUnauthorized(err), "%v", err)
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Empty(t, list.Items)
}

func TestExternalRejectsBadCredentials(t *testing.T) {
	e := newExtEnv(t, nil, false)
	for name, tok := range map[string]string{
		"wrong audience": e.jwt(map[string]any{"aud": []string{"another-service"}}),
		"expired":        e.jwt(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
		"unknown opaque": "ak-nobody",
		"none":           "",
	} {
		t.Run(name, func(t *testing.T) {
			c, err := extParse(t, http.MethodGet, "/api/v1/workloads", tok)
			require.True(t, apierrors.IsUnauthorized(err), "%v", err)
			require.Empty(t, c.GetString(common.UserId))
		})
	}
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Empty(t, list.Items, "a refused credential creates no user")
}

// Groups become roles when the request is authorized, and are never stored.
func TestExternalGroupsMapToRolesPerRequest(t *testing.T) {
	e := newExtEnv(t, adminMapping, false)
	ac := &AccessController{Client: e.cli}

	check := func(groups []string) error {
		c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"groups": groups}))
		require.NoError(t, err)
		return ac.AuthorizeSystemAdmin(AccessInput{Context: c.Request.Context(), UserId: c.GetString(common.UserId)}, false)
	}
	require.NoError(t, check([]string{"platform-admins"}))
	require.Error(t, check([]string{"team-a"}), "a group that maps to no admin role gives none")
	require.NoError(t, check([]string{"platform-admins", "team-a"}))
	require.Error(t, check(nil), "the next request without the group has no admin rights: nothing was remembered")

	u := e.user(extUser)
	require.Empty(t, u.Spec.Roles, "the record never gained a role")
	require.Empty(t, u.Spec.Resources)

	// GetRoles sees the mapped roles too.
	require.NoError(t, e.cli.Create(context.Background(), &v1.Role{ObjectMeta: roleMeta(string(v1.SystemAdminRole))}))
	c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(nil))
	require.NoError(t, err)
	roles := ac.GetRoles(c.Request.Context(), e.user(extUser))
	require.Len(t, roles, 1)
	require.Equal(t, string(v1.SystemAdminRole), roles[0].Name)
}

// RFC 7662 servers answer "active" for any valid token they issued, for any client. With
// [oidc, introspection] a JWT that OIDC refuses for its audience goes on to introspection,
// which must not accept it either: the audience check holds on both paths.
func TestExternalIntrospectionChecksTheAudience(t *testing.T) {
	e := newExtEnvWith(t, nil, false, nil) // an answer must name the audience
	wrongAud := e.jwt(map[string]any{"aud": []string{"another-service"}})
	e.revUsers[wrongAud] = map[string]any{"sub": extUser, "username": "alice", "aud": []string{"another-service"}}
	e.revUsers["ak-other-rp"] = map[string]any{"sub": extUser, "username": "alice", "client_id": "another-rp"}
	e.revUsers["ak-no-aud"] = map[string]any{"sub": extUser, "username": "alice"}
	e.revUsers["ak-ours"] = map[string]any{"sub": extUser, "username": "alice", "aud": extAudience}
	e.revUsers["ak-ours-client"] = map[string]any{"sub": extUser, "username": "alice", "client_id": extAudience}

	for name, tt := range map[string]struct {
		token    string
		accepted bool
	}{
		"the JWT OIDC refused for its audience, vouched for by the IdP": {wrongAud, false},
		"a token minted for another client":                             {"ak-other-rp", false},
		"an answer that names no audience":                              {"ak-no-aud", false},
		"an answer with our audience":                                   {"ak-ours", true},
		"an answer whose client is our audience":                        {"ak-ours-client", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := extParse(t, http.MethodGet, "/api/v1/workloads", tt.token)
			if tt.accepted {
				require.NoError(t, err)
				return
			}
			require.True(t, apierrors.IsUnauthorized(err), "%v", err)
		})
	}
	// Only the accepted credentials provisioned the user.
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Len(t, list.Items, 1)
}

func TestExternalFrozenByTheAuthenticator(t *testing.T) {
	e := newExtEnv(t, adminMapping, false)
	e.revUsers["tok"] = map[string]any{"sub": "frozen-id", "username": "f", "restricted": true}
	c, err := extParse(t, http.MethodGet, "/api/v1/workloads", "tok")
	require.NoError(t, err)
	ac := &AccessController{Client: e.cli}
	err = ac.Authorize(AccessInput{Context: c.Request.Context(), UserId: "frozen-id", ResourceKind: "workload", Verb: v1.GetVerb})
	require.Error(t, err)
	require.False(t, e.user("frozen-id").IsRestricted(), "frozen for this request only; the record is the user's to keep")
}

// Delegated credentials may not reach credentials, users or secrets, through the real
// authentication entry point.
func TestExternalDelegatedTokenExclusions(t *testing.T) {
	e := newExtEnv(t, adminMapping, false)
	tok := e.delegated("safe.api")
	for _, tt := range []struct{ name, method, path string }{
		{"create api key", http.MethodPost, "/api/v1/apikeys"},
		{"delete api key", http.MethodDelete, "/api/v1/apikeys/1"},
		{"read secret", http.MethodGet, "/api/v1/secrets/s1"},
		{"create secret", http.MethodPost, "/api/v1/secrets"},
		{"list users", http.MethodGet, "/api/v1/users"},
		{"read another user", http.MethodGet, "/api/v1/users/someone-else"},
		{"read another user's settings", http.MethodGet, "/api/v1/users/someone-else/settings"},
		{"change a user's roles", http.MethodPatch, "/api/v1/users/u1"},
		{"add an ssh key", http.MethodPost, "/api/v1/publickeys"},
		{"reveal the gateway key", http.MethodGet, "/api/v1/llm-gateway/binding/reveal"},
		{"platform key", http.MethodPost, "/api/v1/auth/verify"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := extParse(t, tt.method, tt.path, tok)
			require.True(t, apierrors.IsForbidden(err), "%v", err)
			require.Contains(t, err.Error(), "not available with a delegated token")
			require.Empty(t, c.GetString(common.UserId), "no identity is established for a refused request")
		})
	}
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Empty(t, list.Items, "a refused request provisions nothing")

	// The same token works for the user's ordinary access, and the actor is recorded.
	c, err := extParse(t, http.MethodGet, "/api/v1/users/self", tok)
	require.NoError(t, err)
	require.Equal(t, extUser, c.GetString(common.UserId))
	require.Equal(t, UserTypeDelegated, c.GetString(common.UserType))
	require.Equal(t, "svc-bot", c.GetString(common.ActorClientId))
	require.Equal(t, "svc-bot", c.GetString(common.VerifiedActorClient))
	require.Equal(t, "jti-1", c.GetString(common.TokenJti))
	require.True(t, IsDelegatedRequest(c))

	// The same user without delegation is not subject to the exclusions.
	_, err = extParse(t, http.MethodPost, "/api/v1/apikeys", e.jwt(nil))
	require.NoError(t, err)
}

// A token that a client got in exchange for the one of another client names both.
func TestExternalDelegatedPriorActor(t *testing.T) {
	e := newExtEnv(t, adminMapping, false)
	tok := e.jwt(map[string]any{"client_id": "svc-claw", "scope": "safe.api",
		"act": map[string]any{"sub": "svc-claw", "act": map[string]any{"sub": "svc-ops"}}})
	c, err := extParse(t, http.MethodGet, "/api/v1/users/self", tok)
	require.NoError(t, err)
	require.Equal(t, "svc-claw", c.GetString(common.VerifiedActorClient))
	require.Equal(t, "svc-ops", c.GetString(common.PriorActor))
}

// A delegated token whose act carries only sub still counts as delegated (RefuseLimitedCredential
// and audit), but VerifiedActorClient stays empty so client allowlists do not match the subject.
func TestExternalDelegatedSubjectOnlyAct(t *testing.T) {
	e := newExtEnv(t, adminMapping, false)
	tok := e.jwt(map[string]any{"act": map[string]any{"sub": "svc-bot"}, "scope": "safe.api"})
	c, err := extParse(t, http.MethodPost, "/api/v1/apikeys", tok)
	require.True(t, apierrors.IsForbidden(err), "%v", err)
	require.Contains(t, err.Error(), "not available with a delegated token")

	c, err = extParse(t, http.MethodGet, "/api/v1/users/self", tok)
	require.NoError(t, err)
	require.Equal(t, UserTypeDelegated, c.GetString(common.UserType))
	require.Equal(t, "svc-bot", c.GetString(common.ActorClientId), "Actor is stored for audit")
	require.Empty(t, c.GetString(common.VerifiedActorClient), "act.sub alone is not a verified client")
	require.True(t, IsDelegatedRequest(c))
	require.NotNil(t, RefuseLimitedCredential(c))
}

// An API key limited to scopes is limited to them, has the exclusions of a delegated credential, and marks the
// request; a key without scopes and a user's own token that carries other scopes are not limited.
func TestExternalScopedKey(t *testing.T) {
	e := newExtEnvWith(t, nil, false, nil)
	key := func(scope string) map[string]any {
		m := map[string]any{"sub": extUser, "username": "u", "aud": extAudience, "token_type": "api_key"}
		if scope != "" {
			m["scope"] = scope
		}
		return m
	}
	e.revUsers["ak-read"], e.revUsers["ak-api"], e.revUsers["ak-plain"] = key("safe.read"), key("safe.api"), key("")
	e.revUsers["ak-other"], e.revUsers["ak-llm"] = key("openid profile"), key("safe.llm")
	e.revUsers["own-token"] = map[string]any{"sub": extUser, "username": "u", "aud": extAudience, "token_type": "access_token", "scope": "openid"}
	for _, tt := range []struct {
		name, method, path, token string
		refusal                   string
	}{
		{"read key reads", http.MethodGet, "/api/v1/workloads", "ak-read", ""},
		{"read key writes", http.MethodPost, "/api/v1/workloads", "ak-read", "the API key scope does not allow this operation"},
		{"read key opens a shell", http.MethodGet, "/api/v1/workloads/w1/pods/p1/webshell", "ak-read", "the API key scope does not allow this operation"},
		{"read key reads a secret", http.MethodGet, "/api/v1/secrets/s1", "ak-read", "not available with a scoped API key"},
		{"read key reads one workload", http.MethodGet, "/api/v1/workloads/w1", "ak-read", ""},
		{"read key deletes", http.MethodDelete, "/api/v1/workloads/w1", "ak-read", "the API key scope does not allow this operation"},
		{"key with no recognised scope reads", http.MethodGet, "/api/v1/workloads", "ak-other", "the API key scope does not allow this operation"},
		{"key with no recognised scope writes", http.MethodPost, "/api/v1/workloads", "ak-other", "the API key scope does not allow this operation"},
		{"llm key calls a model", http.MethodPost, "/api/v1/llm-proxy/v1/messages", "ak-llm", ""},
		{"llm key lists the keys of the gateway", http.MethodGet, "/api/v1/llm-proxy/key/list", "ak-llm", "the API key scope does not allow this operation"},
		{"llm key lists workloads", http.MethodGet, "/api/v1/workloads", "ak-llm", "the API key scope does not allow this operation"},
		{"llm key creates a workload", http.MethodPost, "/api/v1/workloads", "ak-llm", "the API key scope does not allow this operation"},
		{"llm key reads its user", http.MethodGet, "/api/v1/users/self", "ak-llm", "the API key scope does not allow this operation"},
		{"llm key reveals the gateway key", http.MethodGet, "/api/v1/llm-gateway/binding/reveal", "ak-llm", "not available with a scoped API key"},
		{"api key writes", http.MethodPost, "/api/v1/workloads", "ak-api", ""},
		{"api key opens a shell", http.MethodGet, "/api/v1/workloads/w1/pods/p1/webshell", "ak-api", ""},
		{"api key creates an API key", http.MethodPost, "/api/v1/apikeys", "ak-api", "not available with a scoped API key"},
		{"api key writes a public key", http.MethodPost, "/api/v1/publickeys", "ak-api", "not available with a scoped API key"},
		{"api key reveals the gateway key", http.MethodGet, "/api/v1/llm-gateway/binding/reveal", "ak-api", "not available with a scoped API key"},
		{"api key verifies a token", http.MethodPost, "/api/v1/auth/verify", "ak-api", "not available with a scoped API key"},
		{"key without scopes reads a secret", http.MethodGet, "/api/v1/secrets/s1", "ak-plain", ""},
		{"own token with another scope writes", http.MethodPost, "/api/v1/workloads", "own-token", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := extParse(t, tt.method, tt.path, tt.token)
			if tt.refusal != "" {
				require.True(t, apierrors.IsForbidden(err), "%v", err)
				require.Contains(t, err.Error(), tt.refusal)
				return
			}
			require.NoError(t, err)
			scoped := tt.token != "ak-plain" && tt.token != "own-token"
			require.Equal(t, scoped, IsScopedKeyRequest(c))
			require.Equal(t, scoped, RefuseLimitedCredential(c) != nil)
			require.False(t, IsDelegatedRequest(c))
		})
	}
}

// TestExternalUserName checks the name of a request and of the user record afterwards. A delegated token without a name
// and a local account have the stored name; an SSO account otherwise follows the credential, also when that names it by
// its ID.
func TestExternalUserName(t *testing.T) {
	delegated := map[string]any{
		"act": map[string]any{"client_id": "svc-bot", "sub": "svc-bot"}, "client_id": "svc-bot",
		"scope": "safe.read", "preferred_username": nil,
	}
	for _, tt := range []struct {
		name     string
		accType  v1.UserType
		claims   map[string]any
		want     string
		wantUser string
	}{
		{"sso, delegated token without a name", v1.SSOUserType, delegated, "stored", "stored"},
		{"sso, named by the token", v1.SSOUserType, nil, "alice", "alice"},
		{"sso, named by its ID", v1.SSOUserType, map[string]any{"preferred_username": extUser}, extUser, extUser},
		{"local, delegated token without a name", v1.DefaultUserType, delegated, "stored", "stored"},
		{"local, named by the token", v1.DefaultUserType, nil, "stored", "stored"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newExtEnv(t, nil, false)
			require.NoError(t, e.cli.Create(context.Background(), &v1.User{
				ObjectMeta: metav1.ObjectMeta{Name: extUser, Annotations: map[string]string{v1.UserNameAnnotation: "stored"}},
				Spec:       v1.UserSpec{Type: tt.accType, Roles: []v1.UserRole{v1.DefaultRole}},
			}))
			c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(tt.claims))
			require.NoError(t, err)
			require.Equal(t, tt.want, c.GetString(common.UserName), "the request")
			require.Equal(t, tt.wantUser, v1.GetUserName(e.user(extUser)), "the user record")
		})
	}
}

func TestExternalDelegatedScope(t *testing.T) {
	e := newExtEnv(t, nil, false)
	read := e.delegated("safe.read")
	_, err := extParse(t, http.MethodGet, "/api/v1/workloads", read)
	require.NoError(t, err)
	_, err = extParse(t, http.MethodPost, "/api/v1/workloads", read)
	require.True(t, apierrors.IsForbidden(err), "%v", err)
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.delegated("profile"))
	require.True(t, apierrors.IsForbidden(err), "no recognised scope allows nothing: %v", err)
}

// A safe.read token reads. A GET that upgrades into a pod shell is not a read: it runs
// commands as the user, so it needs safe.api, through the real authentication entry point.
func TestExternalDelegatedReadScopeCannotOpenAShell(t *testing.T) {
	e := newExtEnv(t, nil, false)
	read, api := e.delegated("safe.read"), e.delegated("safe.api")
	upgrade := http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}
	const shell = "/api/v1/workloads/w1/pods/p1/webshell"
	for _, tt := range []struct {
		name    string
		path    string
		headers http.Header
		token   string
		allowed bool
	}{
		{"read scope, web shell upgrade", shell, upgrade, read, false},
		{"read scope, web shell route without upgrade headers", shell, nil, read, false},
		{"read scope, upgrade on a route nobody listed", "/api/v1/workloads/w1/stream", upgrade, read, false},
		{"read scope, plain read of the same workload", "/api/v1/workloads/w1", nil, read, true},
		{"api scope, web shell upgrade", shell, upgrade, api, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := extParseWith(t, http.MethodGet, tt.path, tt.token, tt.headers)
			if tt.allowed {
				require.NoError(t, err)
				require.Equal(t, extUser, c.GetString(common.UserId))
				return
			}
			require.True(t, apierrors.IsForbidden(err), "%v", err)
			require.Contains(t, err.Error(), "the token scope does not allow this operation")
			require.Empty(t, c.GetString(common.UserId), "no identity is established for a refused request")
		})
	}
	// The same user, not delegated, is not subject to the scope.
	_, err := extParseWith(t, http.MethodGet, shell, e.jwt(nil), upgrade)
	require.NoError(t, err)
}

func TestExternalIntrospectionCookieAndOutage(t *testing.T) {
	e := newExtEnv(t, nil, false)
	e.revUsers["session"] = map[string]any{"sub": "bob-id", "username": "bob", "groups": []string{"g"}}
	gin.SetMode(gin.TestMode)
	call := func() (*gin.Context, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workloads", nil)
		c.Request.AddCookie(&http.Cookie{Name: CookieToken, Value: "session"})
		return c, ParseToken(c)
	}
	c, err := call()
	require.NoError(t, err)
	require.Equal(t, "bob-id", c.GetString(common.UserId))

	// The authenticator goes down after the cache entry has aged past its TTL: the
	// credential seen a moment ago keeps working (stale_if_error)...
	time.Sleep(80 * time.Millisecond)
	e.revMode.Store("503")
	c, err = call()
	require.NoError(t, err)
	require.Equal(t, "bob-id", c.GetString(common.UserId))

	// ...but one never seen gets 503: not a pass, and not a 401 either.
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", "ak-never-seen")
	require.True(t, apierrors.IsServiceUnavailable(err), "%v", err)
	require.EqualValues(t, http.StatusServiceUnavailable, err.(apierrors.APIStatus).Status().Code)
}

func TestExternalFallsThroughToBuiltin(t *testing.T) {
	e := newExtEnv(t, nil, true)
	defer setupDefaultToken(t)()
	// The introspection endpoint does not know this credential; the built-in mode at the end of the chain does.
	c, err := extParse(t, http.MethodGet, "/api/v1/users/self", generateTestToken(t, "local-admin", "admin"))
	require.NoError(t, err)
	require.Equal(t, "local-admin", c.GetString(common.UserId))
	list := &v1.UserList{}
	require.NoError(t, e.cli.List(context.Background(), list))
	require.Empty(t, list.Items, "the built-in path provisions nothing")

	// Through an outage of the introspection endpoint too: a local administrator still gets in.
	e.revMode.Store("503")
	c, err = extParse(t, http.MethodGet, "/api/v1/users/self", generateTestToken(t, "local-admin2", "admin"))
	require.NoError(t, err)
	require.Equal(t, "local-admin2", c.GetString(common.UserId))

	// And an unknown credential is still refused.
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", "garbage-credential")
	require.Error(t, err)
}

func roleMeta(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name} }

// The record of a user the identity isolates has the role from the first request on, and none of the other roles of the
// groups. A request with such an identity is limited, and its workloads are marked, also while the record does not have
// the role yet.
func TestIsolatedUserOfTheIdentity(t *testing.T) {
	mappings := []map[string]any{{"group": "platform-admins", "roles": []string{"system-admin"}},
		{"group": "leads", "roles": []string{"long-runtime"}}}
	e := newExtEnv(t, mappings, false)
	c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"groups": []string{"leads", "isolated-user"}}))
	require.NoError(t, err)
	require.Contains(t, e.user(extUser).Spec.Roles, v1.IsolatedUserRole)
	require.NotContains(t, e.user(extUser).Spec.Roles, v1.UserRole("long-runtime"))
	record := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: extUser}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}
	require.NotContains(t, extauth.ApplyOverlay(c.Request.Context(), record).Spec.Roles, v1.DefaultRole)

	admin := newExtEnv(t, mappings, false)
	_, err = extParse(t, http.MethodGet, "/api/v1/workloads", admin.jwt(nil))
	require.NoError(t, err)
	require.NotContains(t, admin.user(extUser).Spec.Roles, v1.IsolatedUserRole)
}

// An API key with directories carries them in the request's context, and is refused what could start or reach a workload
// outside the checks of its mounts.
func TestExternalKeyDirectories(t *testing.T) {
	e := newExtEnvWith(t, nil, false, nil)
	key := func(scope string, dirs ...any) map[string]any {
		m := map[string]any{"sub": extUser, "username": "u", "aud": extAudience, "token_type": "api_key", "scope": scope}
		if len(dirs) > 0 {
			m["directories"] = dirs
		}
		return m
	}
	dir := map[string]any{"workspace": "ws-a", "path": "/shared/x", "read_only": true}
	e.revUsers["ak-dir"], e.revUsers["ak-api"], e.revUsers["ak-dir-read"] = key("safe.api", dir), key("safe.api"), key("safe.read", dir)
	for _, tt := range []struct{ method, path, token, refusal string }{
		{http.MethodPost, "/api/v1/workloads", "ak-dir", ""},
		{http.MethodGet, "/api/v1/workspaces/ws-a", "ak-dir", ""},
		{http.MethodPost, "/api/v1/opsjobs", "ak-dir", "not available with an API key limited to directories"},
		{http.MethodPost, "/api/v1/opsjobs", "ak-api", ""},
		{http.MethodPost, "/api/v1/apikeys", "ak-dir", "not available with a scoped API key"},
		{http.MethodPost, "/api/v1/auth/verify", "ak-dir", "not available with a scoped API key"},
		{http.MethodPost, "/api/v1/workloads", "ak-dir-read", "the API key scope does not allow this operation"},
	} {
		c, err := extParse(t, tt.method, tt.path, tt.token)
		if tt.refusal != "" {
			require.True(t, apierrors.IsForbidden(err), "%s %s: %v", tt.method, tt.path, err)
			require.Contains(t, err.Error(), tt.refusal)
			continue
		}
		require.NoError(t, err)
		want := []extauth.KeyDirectory{{Workspace: "ws-a", Path: "/shared/x", ReadOnly: true}}
		if tt.token == "ak-api" {
			want = nil
		}
		require.Equal(t, want, extauth.KeyDirectories(c.Request.Context()))
	}
}

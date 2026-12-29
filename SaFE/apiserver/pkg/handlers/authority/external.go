/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkspace "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workspace"
)

const (
	// UserTypeExternal is the user type recorded for requests authenticated by the external chain.
	UserTypeExternal = "external"
	// UserTypeDelegated is the user type recorded for requests made with a delegated credential.
	UserTypeDelegated = "delegated"
)

// externalAuth is the state of the external mode. It is nil in builtin mode.
type externalAuth struct {
	chain    *extauth.Chain
	mappings []commonconfig.AuthGroupMapping
	// keyActors are the client ids (auth.key_actors) of the parties that may call POST /auth/verify with
	// a delegated token. Empty: none may.
	keyActors map[string]struct{}
	client    client.Client
}

var externalState atomic.Pointer[externalAuth]

// InitExternalAuth builds the authenticator chain when auth.mode is external. Builtin mode,
// the default, leaves the chain unset and ParseToken stays the local one. An external mode
// that cannot be built is an error: it must not start as builtin.
func InitExternalAuth(cli client.Client) error {
	if err := commonconfig.CheckAuthMode(); err != nil {
		return err
	}
	if commonconfig.GetAuthMode() != commonconfig.AuthModeExternal {
		externalState.Store(nil)
		// The one thing builtin mode takes from the external configuration: POST /auth/verify answering the
		// delegated tokens of auth.key_actors (builtin_key_actors.go). Off unless both are configured.
		initBuiltinKeyActors(cli)
		return nil
	}
	builtinKeyActorState.Store(nil)
	cfgs, err := commonconfig.GetAuthenticators()
	if err != nil {
		return err
	}
	mappings, err := commonconfig.GetAuthGroupMappings()
	if err != nil {
		return err
	}
	for i, m := range mappings {
		if strings.HasPrefix(m.Group, v1.TeamGroupPrefix) {
			return fmt.Errorf("auth.group_mappings[%d]: the group %q carries the prefix %q, which is reserved for teams",
				i, m.Group, v1.TeamGroupPrefix)
		}
	}
	chain, err := buildChain(cfgs)
	if err != nil {
		return err
	}
	if err = refuseLoginAudience(cfgs); err != nil {
		return err
	}
	keyActors := map[string]struct{}{}
	for _, a := range commonconfig.GetAuthKeyActors() {
		keyActors[a] = struct{}{}
	}
	externalState.Store(&externalAuth{chain: chain, mappings: mappings, keyActors: keyActors, client: cli})
	klog.Infof("external authentication enabled with %d authenticator(s)", chain.Len())
	if len(keyActors) > 0 {
		klog.Infof("%d client(s) may fetch the keys of the user a delegated token acts for (auth.key_actors)", len(keyActors))
	}
	warnStoredPlatformRoles(cfgs)
	return nil
}

// warnStoredPlatformRoles tells the operator at start-up what external mode does to the accounts
// the apiserver holds itself, so that a deployment that relied on a local administrator finds out
// when it starts and not during an outage of the identity provider: the platform roles stored on
// user objects stop counting, so such an account is an ordinary user. A builtin entry in the chain
// does not bring them back; it only keeps the credentials working.
func warnStoredPlatformRoles(cfgs []commonconfig.AuthenticatorConfig) {
	roles := make([]string, 0, len(extauth.PlatformRoles))
	for _, r := range extauth.PlatformRoles {
		roles = append(roles, string(r))
	}
	msg := fmt.Sprintf("auth.mode is external: the platform roles (%s) come only from auth.group_mappings; "+
		"the ones stored on user objects no longer count, so a local administrator is an ordinary user",
		strings.Join(roles, ", "))
	for _, c := range cfgs {
		if strings.EqualFold(c.Type, "builtin") {
			msg += "; the builtin authenticator in auth.authenticators still accepts the sessions and API keys of local " +
				"accounts, but as ordinary users, so no local account can administer the platform while the identity " +
				"provider is down (recovering means setting auth.mode back to builtin)"
			break
		}
	}
	klog.Warning(msg)
}

// refuseLoginAudience refuses an external chain that would take the console's ID token as a credential.
// That token (audience sso.login.client_id) only proves to this apiserver, once, at sign-in, that the
// browser was given the code; the browser's credential is the identity provider's own session, which
// the identity provider and every service asking it accept. A chain that also accepted the ID token
// would let the console count as signed in where nothing else does.
func refuseLoginAudience(cfgs []commonconfig.AuthenticatorConfig) error {
	if !commonconfig.IsSSOLoginEnable() {
		return nil
	}
	login := commonconfig.GetSSOLoginClientId()
	if login == "" {
		return errors.New("sso.login.enable is set but sso.login.client_id is empty")
	}
	for i, c := range cfgs {
		if strings.EqualFold(c.Type, "oidc") && c.Audience == login {
			return fmt.Errorf("auth.authenticators[%d] is an oidc entry for audience %q, which is sso.login.client_id: "+
				"the console's ID token must not be a credential; remove that entry", i, login)
		}
	}
	return nil
}

func buildChain(cfgs []commonconfig.AuthenticatorConfig) (*extauth.Chain, error) {
	if len(cfgs) == 0 {
		return nil, errors.New("auth.mode is external but auth.authenticators is empty")
	}
	if !commonconfig.AllowOIDCOnly() {
		fallback := false
		for _, c := range cfgs {
			t := strings.ToLower(c.Type)
			if t == "introspection" || t == "builtin" {
				fallback = true
				break
			}
		}
		if !fallback {
			return nil, errors.New("auth.mode is external but auth.authenticators has no introspection or builtin entry; set auth.allow_oidc_only to accept an oidc-only chain")
		}
	}
	var list []extauth.Authenticator
	for i, c := range cfgs {
		dur := func(name, v string) (time.Duration, error) {
			if v == "" {
				return 0, nil
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return 0, fmt.Errorf("auth.authenticators[%d].%s: %w", i, name, err)
			}
			return d, nil
		}
		switch strings.ToLower(c.Type) {
		case "oidc":
			skew, err := dur("clock_skew", c.ClockSkew)
			if err != nil {
				return nil, err
			}
			ttl, err := dur("jwks_cache_ttl", c.JWKSCacheTTL)
			if err != nil {
				return nil, err
			}
			a, err := extauth.NewOIDCAuthenticator(extauth.OIDCConfig{
				Name: c.Name, Issuer: c.Issuer, Audience: c.Audience, JWKSURL: c.JWKSURL,
				JWKSCacheTTL: ttl, ClockSkew: skew,
				IDClaim: c.IDClaim, UsernameClaim: c.UsernameClaim, EmailClaim: c.EmailClaim, GroupsClaim: c.GroupsClaim,
				TeamsClaim: c.TeamsClaim,
			})
			if err != nil {
				return nil, fmt.Errorf("auth.authenticators[%d]: %w", i, err)
			}
			list = append(list, a)
		case "introspection":
			var d [4]time.Duration
			for j, f := range []struct{ n, v string }{
				{"timeout", c.Timeout}, {"cache_ttl", c.CacheTTL}, {"cache_negative_ttl", c.CacheNegativeTTL}, {"stale_if_error", c.StaleIfError},
			} {
				var err error
				if d[j], err = dur(f.n, f.v); err != nil {
					return nil, err
				}
			}
			a, err := extauth.NewIntrospectionAuthenticator(extauth.IntrospectionConfig{
				Name: c.Name, URL: c.URL, Issuer: c.Issuer, CABundle: c.CABundle,
				Audience: c.Audience, AllowMissingAudience: c.AllowMissingAudience,
				ClientID: c.ClientID, ClientIDFile: c.ClientIDFile, ClientSecretFile: c.ClientSecretFile,
				Timeout: d[0], CacheTTL: d[1], CacheNegativeTTL: d[2], StaleIfError: d[3],
			})
			if err != nil {
				return nil, fmt.Errorf("auth.authenticators[%d]: %w", i, err)
			}
			list = append(list, a)
		case "builtin":
			list = append(list, extauth.Builtin{})
		default:
			return nil, fmt.Errorf("auth.authenticators[%d]: unknown type %q", i, c.Type)
		}
	}
	return extauth.NewChain(list...), nil
}

// parseExternal authenticates a request with the configured chain. handled is false
// when the chain reached the built-in mode and the caller must run it.
func parseExternal(c *gin.Context, st *externalAuth) (handled bool, err error) {
	cred := extauth.Credentials{ClientIP: c.ClientIP()}
	cred.Bearer = GetBearerToken(c)
	if cookie, cerr := c.Cookie(CookieToken); cerr == nil {
		cred.Cookie = cookie
		cred.UserType, _ = c.Cookie(common.UserType)
	} else {
		cred.UserType = c.GetHeader("UserType")
	}
	if cred.Empty() {
		// Nothing to authenticate. The built-in mode, if it is in the chain, answers
		// "token not present" itself, as it always has.
		apimetrics.AuthFailuresTotal.WithLabelValues("missing").Inc()
		return true, commonerrors.NewUnauthorized("token not present")
	}

	id, builtin, aerr := st.authenticate(c.Request.Context(), cred, c.Request.URL.Path)
	if aerr != nil {
		return true, aerr
	}
	if builtin {
		return false, nil
	}

	if id.Delegated() {
		// Enforced here, for every caller of ParseToken, whoever issued the credential.
		if capability, forbidden := extauth.Forbidden(c.Request.Method, c.Request.URL.Path); forbidden {
			klog.Warningf("delegated credential refused: capability %s, actor %s, user %s", capability, id.Actor, id.ID)
			apimetrics.AuthFailuresTotal.WithLabelValues("delegated_forbidden").Inc()
			return true, commonerrors.NewForbidden("this operation is not available with a delegated token")
		}
		if !extauth.ScopeAllows(id.Scopes, c.Request) {
			apimetrics.AuthFailuresTotal.WithLabelValues("delegated_scope").Inc()
			return true, commonerrors.NewForbidden("the token scope does not allow this operation")
		}
	}
	if id.ScopedKey {
		// A scoped API key has the capability exclusions of a delegated credential and is limited to its scopes.
		if capability, forbidden := extauth.Forbidden(c.Request.Method, c.Request.URL.Path); forbidden {
			klog.Warningf("scoped API key refused: capability %s, user %s", capability, id.ID)
			apimetrics.AuthFailuresTotal.WithLabelValues("scoped_key_forbidden").Inc()
			return true, commonerrors.NewForbidden("this operation is not available with a scoped API key")
		}
		if !extauth.ScopeAllows(id.Scopes, c.Request) {
			apimetrics.AuthFailuresTotal.WithLabelValues("scoped_key_scope").Inc()
			return true, commonerrors.NewForbidden("the API key scope does not allow this operation")
		}
		if len(id.Directories) > 0 && !extauth.DirectoryKeyAllows(c.Request) {
			apimetrics.AuthFailuresTotal.WithLabelValues("scoped_key_directories").Inc()
			return true, commonerrors.NewForbidden("this operation is not available with an API key limited to directories")
		}
	}

	user, err := st.provision(c.Request.Context(), id)
	if err != nil {
		return true, err
	}

	ctx := extauth.WithOverlay(c.Request.Context(), st.overlay(c.Request.Context(), id))
	c.Request = c.Request.WithContext(extauth.WithKeyDirectories(ctx, id.Directories))
	userType := UserTypeExternal
	if id.Delegated() {
		userType = UserTypeDelegated
		// ActorClientId is Actor for audit and IsDelegatedRequest (Actor is never empty on a
		// delegated credential). VerifiedActorClient is the narrower client id for allowlists;
		// it is empty when act names only a subject.
		c.Set(common.ActorClientId, id.Actor)
		c.Set(common.VerifiedActorClient, id.ActorClient)
		c.Set(common.PriorActor, id.PriorActor)
		c.Set(common.TokenJti, id.Jti)
	}
	if id.ScopedKey {
		c.Set(common.ScopedApiKey, true)
	}
	c.Set(common.UserId, id.ID)
	c.Set(common.UserName, userName(id, user))
	c.Set(common.UserType, userType)
	klog.Infof("external authentication accepted user %s (type %s)", id.ID, userType)
	return true, nil
}

// authenticate runs the chain on the credentials. builtin is true when the chain reached the
// built-in mode: no identity provider decided, and the caller runs the built-in path. A failure is
// returned as the error the caller answers with (401 for a credential that is rejected, 503 for an
// authenticator that could not decide), after it is counted; it is the one answer ParseToken and
// POST /auth/verify share, so the same credential gets the same verdict on both.
func (st *externalAuth) authenticate(ctx context.Context, cred extauth.Credentials, path string) (id *extauth.Identity, builtin bool, err error) {
	id, aerr := st.chain.Authenticate(ctx, cred)
	switch {
	case aerr == nil:
		return id, false, nil
	case errors.Is(aerr, extauth.ErrBuiltin):
		return nil, true, nil
	}
	var unavailable *extauth.UnavailableError
	if errors.As(aerr, &unavailable) {
		klog.ErrorS(aerr, "authentication unavailable", "path", path)
		apimetrics.AuthFailuresTotal.WithLabelValues("unavailable").Inc()
		// Never a pass: the caller is told to retry, not that its credential is bad.
		return nil, false, apierrors.NewServiceUnavailable("the authentication service is unavailable")
	}
	apimetrics.AuthFailuresTotal.WithLabelValues("invalid").Inc()
	return nil, false, commonerrors.NewUnauthorized(ErrInvalidToken)
}

// isKeyActor reports whether the party behind a delegated identity is named in auth.key_actors. Only a client
// id counts, and an exact match: the member of the token's "act" claim that is a client id (extauth.Identity
// ActorClient), never the "sub" of one that is only a subject of the issuer, which can be a user.
func (st *externalAuth) isKeyActor(id *extauth.Identity) bool {
	if id.ActorClient == "" {
		return false
	}
	_, ok := st.keyActors[id.ActorClient]
	return ok
}

// provision makes sure the user record of an authenticated identity exists (ensureUser) and returns
// it. A failure is counted and returned as the error the caller answers with.
func (st *externalAuth) provision(ctx context.Context, id *extauth.Identity) (*v1.User, error) {
	user, err := st.ensureUser(ctx, id)
	if err != nil {
		klog.ErrorS(err, "failed to provision user", "user", id.ID)
		apimetrics.AuthFailuresTotal.WithLabelValues("provision").Inc()
		if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || errors.Is(err, errInvalidUserId) {
			return nil, commonerrors.NewUnauthorized(ErrInvalidToken)
		}
		return nil, err
	}
	return user, nil
}

// overlay is what the identity adds to its user record for the request: the roles and workspaces
// its groups map to, the workspaces its teams are bound to, and its restriction.
func (st *externalAuth) overlay(ctx context.Context, id *extauth.Identity) *extauth.Overlay {
	o := extauth.MapGroups(id.ID, id.Groups, st.mappings, id.Restricted)
	extauth.AddTeams(o, id.Teams, st.teamLookup(ctx))
	return o
}

// teamLookup returns the lookup of the workspaces bound to a team, read from the Workspace cache
// through the commonworkspace.TeamIndex index. A team whose workspaces cannot be read grants none.
func (st *externalAuth) teamLookup(ctx context.Context) extauth.TeamWorkspaceLookup {
	if st.client == nil {
		return nil
	}
	return func(team string) map[string]v1.WorkspaceTeamRole {
		bound, err := commonworkspace.TeamWorkspaces(ctx, st.client, team)
		if err != nil {
			commonworkspace.LogTeamLookupError(err, team)
			return nil
		}
		return bound
	}
}

var errInvalidUserId = errors.New("the authenticated user id is not a valid resource name")

// ensureUser creates the user record the first time an identity is seen. For a record
// that already exists it refreshes the name, email and preferred name annotations, best effort: roles
// are not touched (the admission webhook gives a new user the default role, and group
// roles are computed per request), and a refresh that fails never fails the request.
// It returns the record as it is after that.
func (st *externalAuth) ensureUser(ctx context.Context, id *extauth.Identity) (*v1.User, error) {
	if errs := validation.IsDNS1123Subdomain(id.ID); len(errs) > 0 {
		return nil, errInvalidUserId
	}
	user := &v1.User{}
	err := st.client.Get(ctx, client.ObjectKey{Name: id.ID}, user)
	if err == nil {
		st.refreshUser(ctx, user, id)
		return user, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	user = &v1.User{
		ObjectMeta: metav1.ObjectMeta{
			Name: id.ID,
			Annotations: map[string]string{
				v1.UserNameAnnotation:          id.Name,
				v1.UserEmailAnnotation:         id.Email,
				v1.UserPreferredNameAnnotation: id.PreferredName,
			},
		},
		Spec: v1.UserSpec{Type: accountType(id)},
	}
	// Stored as a SCIM push stores it, for the credentials that carry no groups. Other roles only the request has.
	if v1.IsContainRole(extauth.MapGroups(id.ID, id.Groups, st.mappings, false).Roles, v1.IsolatedUserRole) {
		user.Spec.Roles = []v1.UserRole{v1.IsolatedUserRole}
	}
	if err = client.IgnoreAlreadyExists(st.client.Create(ctx, user)); err != nil {
		return nil, err
	}
	return user, nil
}

// userName is the name of the user the identity stands for. It is the one of the user record for a
// local account, whose record SaFE manages, and for a credential without a name, such as a delegated
// token. Otherwise it is the one the credential carries.
func userName(id *extauth.Identity, user *v1.User) string {
	if name := v1.GetUserName(user); name != "" && (id.Unnamed || user.Spec.Type == v1.DefaultUserType) {
		return name
	}
	return id.Name
}

// accountType is the user type to store. A username/password account is default. An answer
// that names anything else, or names nothing, is sso.
func accountType(id *extauth.Identity) v1.UserType {
	if id != nil && id.AccountType == string(v1.DefaultUserType) {
		return v1.DefaultUserType
	}
	return v1.SSOUserType
}

// CheckExternalDeployment rejects an external configuration that cannot sign in, grant an
// administrator, or register its SCIM target while SCIM is enabled: that needs the identity service
// URL and an introspection client (identity.CheckRegistration). Builtin mode returns nil.
func CheckExternalDeployment() error {
	if commonconfig.GetAuthMode() != commonconfig.AuthModeExternal {
		return nil
	}
	if strings.TrimSpace(commonconfig.GetAuthLoginURL()) == "" {
		return errors.New("auth.mode is external but auth.login_url is empty")
	}
	mappings, err := commonconfig.GetAuthGroupMappings()
	if err != nil {
		return err
	}
	admin := false
	for _, m := range mappings {
		for _, role := range m.Roles {
			if role == string(v1.SystemAdminRole) {
				admin = true
			}
		}
	}
	if !admin {
		return errors.New("auth.mode is external but auth.group_mappings grants system-admin to no group")
	}
	if commonconfig.IsSCIMEnabled() {
		if err = identity.CheckRegistration(); err != nil {
			return fmt.Errorf("auth.scim is enabled but its target cannot be registered with the identity service: %w", err)
		}
	}
	return nil
}

// refreshUser makes the name, email and preferred name annotations of an existing record follow the
// identity's claims. The name and email annotations are display metadata. The preferred name
// annotation is execution metadata: new workloads take their run-as account from it, while
// workloads that already exist keep the account stamped at submission. The refresh is best
// effort: an error is logged and the request goes on, and the next request tries again.
// The account type and its other fields are never changed, and a record that is not an SSO
// user is left alone: the identity provider names an existing local account (Spec.Type
// default) by its user id, but the account stays what it is. Its user name is immutable,
// the user webhook refuses a patch that changes it, and a login through the provider is no
// reason to rewrite a record that SaFE manages.
func (st *externalAuth) refreshUser(ctx context.Context, user *v1.User, id *extauth.Identity) {
	if user.Spec.Type != v1.SSOUserType {
		return
	}
	patch := client.MergeFrom(user.DeepCopy())
	changed := false
	// The preferred name is refreshed only from an SSO answer: an answer that names a default account
	// for an SSO record is not the same account, so the record keeps the preferred name it has.
	preferred := id.PreferredName
	if accountType(id) != v1.SSOUserType {
		preferred = ""
	}
	for k, val := range map[string]string{
		v1.UserNameAnnotation:          userName(id, user),
		v1.UserEmailAnnotation:         id.Email,
		v1.UserPreferredNameAnnotation: preferred,
	} {
		if val != "" && v1.GetAnnotation(user, k) != val {
			v1.SetAnnotation(user, k, val)
			changed = true
		}
	}
	if !changed {
		return
	}
	if err := st.client.Patch(ctx, user, patch); err != nil {
		klog.ErrorS(err, "failed to refresh the annotations of an existing user; continuing", "user", id.ID)
	}
}

// IsDelegatedRequest reports whether the request was authenticated with a delegated credential.
func IsDelegatedRequest(c *gin.Context) bool {
	return c.GetString(common.UserType) == UserTypeDelegated && c.GetString(common.ActorClientId) != ""
}

// IsScopedKeyRequest reports whether the request was authenticated with an API key limited to scopes.
func IsScopedKeyRequest(c *gin.Context) bool {
	return c.GetBool(common.ScopedApiKey)
}

// RefuseLimitedCredential returns the refusal of an operation that a delegated credential and a scoped API key
// do not have, nil when the request was authenticated with neither.
func RefuseLimitedCredential(c *gin.Context) error {
	switch {
	case IsDelegatedRequest(c):
		return commonerrors.NewForbidden("this operation is not available with a delegated token")
	case IsScopedKeyRequest(c):
		return commonerrors.NewForbidden("this operation is not available with a scoped API key")
	}
	return nil
}

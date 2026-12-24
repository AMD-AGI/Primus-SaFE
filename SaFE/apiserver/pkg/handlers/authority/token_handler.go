/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

const (
	ErrTokenExpire  = "The user's token has expired, please login again"
	ErrInvalidToken = "The user's token is invalid, please login first"
	TokenDelim      = ":"
)

type TokenItem struct {
	UserId   string
	UserType string
	Expire   int64
}

// ParseToken parses the token from request (cookie or header)
// It first tries API Key authentication, then falls back to regular token authentication
func ParseToken(c *gin.Context) error {
	// In external mode the configured authenticator chain decides first; when the chain
	// reaches the built-in mode, or the mode is builtin (the default), the code below runs.
	st := externalState.Load()
	if st != nil {
		handled, err := parseExternal(c, st)
		if handled || err != nil {
			return err
		}
	}
	err := parseBuiltin(c)
	if err == nil && st != nil {
		// The chain reached the built-in mode, so no identity provider vouched for this request,
		// and the platform roles come only from identity providers: the user is an ordinary
		// one, whatever the user object stores. There is no local-account exception.
		c.Request = c.Request.WithContext(WithoutIdentity(c.Request.Context(), c.GetString(common.UserId)))
	}
	return err
}

// WithoutIdentity returns ctx for a user that no identity provider vouched for, the rule of
// every credential the apiserver accepts on its own in external mode (a built-in session or
// API key): the user adds nothing to the record and holds no platform role,
// whatever the user object stores (extauth.PlatformRoles). In builtin mode, the default, it
// returns ctx as it is: the stored roles are the roles.
func WithoutIdentity(ctx context.Context, userId string) context.Context {
	st := externalState.Load()
	if st == nil {
		return ctx
	}
	return extauth.WithOverlay(ctx, builtinOverlay(ctx, st, userId))
}

// WithRecordedGroups returns ctx for a user authenticated by a credential the apiserver accepts on
// its own (an SSH public key) whose groups and teams the identity service pushed by SCIM. The overlay
// is the one those groups map to plus the workspaces those teams are bound to, so a platform role or
// workspace the identity grants applies and a role only the user object stores does not. A user with
// no recorded groups or teams, or any user while SCIM is disabled (the record is no longer
// maintained), gets the overlay of WithoutIdentity. In builtin mode it returns ctx as it is. A user
// whose groups are not known is isolated when a group can isolate a user (isolateUnknown).
func WithRecordedGroups(ctx context.Context, user *v1.User) context.Context {
	st := externalState.Load()
	if st == nil || user == nil {
		return ctx
	}
	if !commonconfig.IsSCIMEnabled() {
		return WithoutIdentity(ctx, user.Name)
	}
	groups := identity.RecordedGroups(user)
	o := extauth.MapGroups(user.Name, groups, st.mappings, false)
	if groups == nil {
		isolateUnknown(st, o)
	}
	extauth.AddTeams(o, identity.RecordedTeams(user), st.teamLookup(ctx))
	return extauth.WithOverlay(ctx, o)
}

// builtinOverlay is the overlay of a user a built-in credential authenticated in external mode:
// no identity provider vouched for it, so it adds nothing and the platform roles are not kept. The
// recorded groups of the user can only isolate the user (isolateAsRecorded).
func builtinOverlay(ctx context.Context, st *externalAuth, userId string) *extauth.Overlay {
	o := extauth.MapGroups(userId, nil, st.mappings, false)
	st.isolateAsRecorded(ctx, o)
	return o
}

// isolateUnknown isolates a user whose groups are not known, when auth.group_mappings grants the isolated
// user role to a group: the user may be in it, and the stored roles would give more access than the identity
// does. It gives no access to a user who has none (Overlay.IsolateUnknown). Without such a mapping it changes
// nothing.
func isolateUnknown(st *externalAuth, o *extauth.Overlay) {
	o.IsolateUnknown = st.groupsIsolate()
}

// groupsIsolate reports whether auth.group_mappings grants the isolated user role to a group.
func (st *externalAuth) groupsIsolate() bool {
	return slices.ContainsFunc(st.mappings, func(m commonconfig.AuthGroupMapping) bool {
		return slices.Contains(m.Roles, string(v1.IsolatedUserRole))
	})
}

// isolateAsRecorded gives the isolated user role to the user of a credential that names no groups when the groups
// recorded by SCIM grant it, or when none are known (isolateUnknown). The recorded groups give nothing else: the
// identity provider answered for this credential without them.
func (st *externalAuth) isolateAsRecorded(ctx context.Context, o *extauth.Overlay) {
	if !st.groupsIsolate() {
		return
	}
	user := &v1.User{}
	if commonconfig.IsSCIMEnabled() && st.client != nil && st.client.Get(ctx, client.ObjectKey{Name: o.UserId}, user) == nil {
		if groups := identity.RecordedGroups(user); groups != nil {
			if slices.Contains(extauth.MapGroups(o.UserId, groups, st.mappings, false).Roles, v1.IsolatedUserRole) {
				o.Roles = append(o.Roles, v1.IsolatedUserRole)
			}
			return
		}
	}
	isolateUnknown(st, o)
}

// builtinRoles returns the roles a built-in credential carries as the apiserver itself sees them:
// in builtin mode the roles stored on the user object, in external mode the same roles without
// the platform ones (see ParseToken). The services that authorize through POST /auth/verify read
// the roles from the response, so it must not hand them what the apiserver no longer honours.
func builtinRoles(userId string, stored []v1.UserRole) []v1.UserRole {
	st := externalState.Load()
	if st == nil {
		return stored
	}
	ctx := extauth.WithOverlay(context.Background(), builtinOverlay(context.Background(), st, userId))
	user := extauth.ApplyOverlay(ctx, &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: userId},
		Spec:       v1.UserSpec{Roles: stored},
	})
	return user.Spec.Roles
}

// parseBuiltin authenticates a request with the apiserver's own API keys, sessions and accounts.
func parseBuiltin(c *gin.Context) error {
	// First, try to authenticate with API key from Authorization: Bearer header
	authHeader := c.GetHeader("Authorization")
	apiKey := ExtractApiKeyFromRequest(authHeader)

	if apiKey != "" {
		// Authenticate using API key
		err := parseApiKeyFromRequest(c, apiKey)
		if err != nil {
			apimetrics.AuthFailuresTotal.WithLabelValues("api_key").Inc()
			return commonerrors.NewUnauthorized(err.Error())
		}
		return nil
	}

	// Fall back to regular token authentication
	err := parseTokenFromRequest(c)
	if err != nil {
		reason := "invalid"
		if strings.Contains(err.Error(), "not present") {
			reason = "missing"
		}
		apimetrics.AuthFailuresTotal.WithLabelValues(reason).Inc()
		return commonerrors.NewUnauthorized(err.Error())
	}
	return nil
}

// parseApiKeyFromRequest validates the API key and sets user info in context
func parseApiKeyFromRequest(c *gin.Context, apiKey string) error {
	apiKeyToken := ApiKeyTokenInstance()
	if apiKeyToken == nil {
		return commonerrors.NewInternalError("API key authentication not initialized")
	}

	// Get client IP for whitelist check
	clientIP := c.ClientIP()

	userInfo, err := apiKeyToken.ValidateApiKey(c.Request.Context(), apiKey, clientIP)
	if err != nil {
		klog.ErrorS(err, "failed to validate API key")
		return err
	}

	c.Set(common.UserId, userInfo.Id)
	c.Set(common.UserName, userInfo.Name)
	c.Set(common.UserType, UserTypeApiKey)
	c.Set(common.ApiKeyId, userInfo.ApiKeyId)
	klog.Infof("API key authentication successful for user: %s (name: %s), apiKeyId: %d", userInfo.Id, userInfo.Name, userInfo.ApiKeyId)
	return nil
}

// parseTokenFromRequest extracts and validates the user token from the request cookie or header.
// It decrypts the token, checks expiration, and sets the user ID in the context.
// Returns an error if the token is missing, invalid, or expired.
func parseTokenFromRequest(c *gin.Context) error {
	rawToken, userType, err := extractTokenAndUserType(c)
	if err != nil {
		return err
	}

	var tokenInstance TokenInterface
	if userType == string(v1.SSOUserType) {
		if !commonconfig.IsSSOEnable() && !commonconfig.IsSSOLoginEnable() {
			return commonerrors.NewNotFoundWithMessage("SSO authentication not initialized")
		}
		if s := SSOInstance(); s != nil {
			tokenInstance = s
		}
	} else {
		tokenInstance = DefaultTokenInstance()
	}
	if tokenInstance == nil {
		return commonerrors.NewInternalError("failed to get token instance")
	}
	userInfo, err := tokenInstance.Validate(c.Request.Context(), rawToken)
	if err != nil {
		klog.ErrorS(err, "failed to validate user token", "userType", userType)
		return commonerrors.NewUnauthorized(ErrInvalidToken)
	}
	c.Set(common.UserId, userInfo.Id)
	c.Set(common.UserName, userInfo.Name)
	c.Set(common.UserType, userType)
	klog.Infof("User %s (name: %s) of type %s validated successfully", userInfo.Id, userInfo.Name, userType)
	return nil
}

// extractTokenAndUserType retrieves token and user type from request
// Tries cookie first, falls back to Bearer token and header for user type
func extractTokenAndUserType(c *gin.Context) (string, string, error) {
	rawToken, err := c.Cookie(CookieToken)
	userType, _ := c.Cookie(common.UserType)
	if err != nil {
		rawToken = GetBearerToken(c)
		userType = c.GetHeader("UserType")
	}
	if rawToken == "" {
		return "", "", commonerrors.NewUnauthorized("token not present")
	}
	return rawToken, userType, nil
}

// CallerBearer returns the credential to forward to the identity service.
// It is the Authorization bearer when the request has one, otherwise the session cookie.
func CallerBearer(c *gin.Context) string {
	if token := GetBearerToken(c); token != "" {
		return token
	}
	token, _ := c.Cookie(CookieToken)
	return token
}

// GetBearerToken extracts the Bearer token from the Authorization header.
// Returns the token string if valid, otherwise returns an empty string.
func GetBearerToken(c *gin.Context) string {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		return ""
	}
	parts := strings.Split(authHeader, " ")
	if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
		return ""
	}
	return parts[1]
}

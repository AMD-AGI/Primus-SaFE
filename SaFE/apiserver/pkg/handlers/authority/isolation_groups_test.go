/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

// When a group can isolate a user, a credential the apiserver accepts on its own isolates every user whose groups are not
// known, and one whose recorded groups are known only by these. Without such a group nothing changes.
func TestIsolationWithUnknownGroups(t *testing.T) {
	record := func(groups []string) *v1.User {
		u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}
		if groups != nil {
			identity.RecordGroups(u, groups)
		}
		return u
	}
	agents := commonconfig.AuthGroupMapping{Group: "agents", Roles: []string{string(v1.IsolatedUserRole)}}
	people := commonconfig.AuthGroupMapping{Group: "people", Roles: []string{string(v1.DefaultRole)}}
	for _, tt := range []struct {
		name     string
		mappings []commonconfig.AuthGroupMapping
		scim     bool
		groups   []string
		want     bool
	}{
		{"in the group", []commonconfig.AuthGroupMapping{agents, people}, true, []string{"agents"}, true},
		{"in another group", []commonconfig.AuthGroupMapping{agents, people}, true, []string{"people"}, false},
		{"in no group", []commonconfig.AuthGroupMapping{agents}, true, []string{}, false},
		{"nothing recorded", []commonconfig.AuthGroupMapping{agents}, true, nil, true},
		{"SCIM off", []commonconfig.AuthGroupMapping{agents}, false, []string{"people"}, true},
		{"no group isolates", []commonconfig.AuthGroupMapping{people}, true, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			user := record(tt.groups)
			scheme := runtime.NewScheme()
			require.NoError(t, v1.AddToScheme(scheme))
			externalState.Store(&externalAuth{mappings: tt.mappings, client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(user).Build()})
			viper.Set("auth.scim.enabled", tt.scim)
			t.Cleanup(func() { externalState.Store(nil); viper.Set("auth.scim.enabled", nil) })
			ctx := WithRecordedGroups(context.Background(), user)
			require.Equal(t, tt.want, IsIsolated(ctx, user))
			if tt.want {
				require.Equal(t, []v1.UserRole{v1.IsolatedUserRole}, extauth.ApplyOverlay(ctx, user).Spec.Roles)
			}
			builtin := WithoutIdentity(context.Background(), user.Name)
			require.Equal(t, tt.want, IsIsolated(builtin, user), "a built-in session or API key")
			require.Equal(t, tt.want, slices.Contains(builtinRoles(user.Name, user.Spec.Roles), v1.IsolatedUserRole), "POST /auth/verify")
		})
	}
}

// An introspected credential whose answer names no groups isolates the user as the recorded groups say, and when none are
// recorded, as a credential without groups does. It takes no other role from the recorded groups.
func TestIsolationOfAnAnswerWithoutGroups(t *testing.T) {
	mapping := []map[string]any{{"group": "agents", "roles": []string{string(v1.IsolatedUserRole)}},
		{"group": "admins", "roles": []string{string(v1.SystemAdminRole)}}}
	for _, tt := range []struct {
		name     string
		mapping  []map[string]any
		answer   map[string]any
		recorded []string
		scim     bool
		want     bool
	}{
		{"nothing recorded", mapping, nil, nil, true, true},
		{"recorded in the group", mapping, nil, []string{"agents"}, true, true},
		{"recorded in another group", mapping, nil, []string{"admins"}, true, false},
		{"recorded, SCIM off", mapping, nil, []string{"admins"}, false, true},
		{"the answer names no group", mapping, map[string]any{"groups": []string{}}, nil, true, false},
		{"the answer names roles", mapping, map[string]any{"roles": []string{"x"}}, []string{"agents"}, true, false},
		{"no group isolates", mapping[1:], nil, nil, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newExtEnv(t, tt.mapping, false)
			viper.Set("auth.scim.enabled", tt.scim)
			t.Cleanup(func() { viper.Set("auth.scim.enabled", nil) })
			answer := map[string]any{"sub": extUser, "username": "u", "token_type": "api_key"}
			for k, v := range tt.answer {
				answer[k] = v
			}
			e.revUsers["ak"] = answer
			_, err := extParse(t, http.MethodGet, "/api/v1/workloads", "ak")
			require.NoError(t, err)
			if tt.recorded != nil {
				u := e.user(extUser)
				identity.RecordGroups(u, tt.recorded)
				require.NoError(t, e.cli.Update(t.Context(), u))
			}
			c, err := extParse(t, http.MethodGet, "/api/v1/workloads", "ak")
			require.NoError(t, err)
			user := e.user(extUser)
			require.Equal(t, tt.want, IsIsolated(c.Request.Context(), user))
			require.False(t, extauth.ApplyOverlay(c.Request.Context(), user).IsSystemAdmin())

			claims := map[string]any{"groups": nil}
			if tt.answer != nil {
				claims["groups"] = []string{}
			}
			c, err = extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(claims))
			require.NoError(t, err)
			require.Equal(t, tt.want, IsIsolated(c.Request.Context(), user), "a JWT")
		})
	}
}

// A claim with an entry that is no name grants nothing by the other entries when a group can isolate the user: the
// recorded groups isolate, whatever role the claim names. Without such a group the names it has count.
func TestIsolationOfAClaimThatIsPartlyRead(t *testing.T) {
	admins := map[string]any{"group": "admins", "roles": []string{string(v1.SystemAdminRole)}}
	agents := map[string]any{"group": "agents", "roles": []string{string(v1.IsolatedUserRole)}}
	for isolates, mapping := range map[bool][]map[string]any{true: {admins, agents}, false: {admins}} {
		e := newExtEnv(t, mapping, false)
		viper.Set("auth.scim.enabled", true)
		t.Cleanup(func() { viper.Set("auth.scim.enabled", nil) })
		_, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"groups": []string{}}))
		require.NoError(t, err)
		u := e.user(extUser)
		identity.RecordGroups(u, []string{"agents"})
		require.NoError(t, e.cli.Update(t.Context(), u))
		c, err := extParse(t, http.MethodGet, "/api/v1/workloads", e.jwt(map[string]any{"groups": []any{"admins", 7}}))
		require.NoError(t, err)
		require.Equal(t, isolates, IsIsolated(c.Request.Context(), u))
		require.Equal(t, !isolates, extauth.ApplyOverlay(c.Request.Context(), u).IsSystemAdmin())
	}
}

// A user whom unknown groups isolate reads the own workloads only, also when no isolated user role comes in place of a base
// role without access.
func TestWorkloadScopeWithUnknownGroups(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	nodes := &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: "node-reader"}, Rules: []v1.PolicyRule{{Resources: []string{"node"},
		GrantedUsers: []string{GrantedWorkspaceUser}, Verbs: []v1.RoleVerb{v1.GetVerb}}}}
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.SelfReadRole, "node-reader"},
		Resources: map[string][]string{common.UserManagedWorkspaces: {"managed"}}}}
	access := &AccessController{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).WithObjects(nodes, user).Build()}
	externalState.Store(&externalAuth{mappings: []commonconfig.AuthGroupMapping{{Group: "agents", Roles: []string{string(v1.IsolatedUserRole)}}}})
	viper.Set("users.base_roles", []string{string(v1.SelfReadRole)})
	t.Cleanup(func() { externalState.Store(nil); viper.Set("users.base_roles", nil) })
	for want, ctx := range map[string]context.Context{"u": WithoutIdentity(t.Context(), "u"), "": t.Context()} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		c.Set(common.UserId, "u")
		scope, err := access.WorkloadScope(c)
		require.NoError(t, err)
		require.Equal(t, want, scope.OwnOnly("ws"))
		require.Empty(t, scope.OwnOnly("managed"))
	}
}

// Unknown groups take access away and give none: the isolated user role comes in place of the default role or a base role
// that gives access, and not to a user whose base role only reads the own record.
func TestUnknownGroupsGiveNoAccess(t *testing.T) {
	agents := commonconfig.AuthGroupMapping{Group: "agents", Roles: []string{string(v1.IsolatedUserRole)}}
	for _, tt := range []struct {
		name         string
		base         []string
		stored, want []v1.UserRole
	}{
		{"no access", []string{"self-read"}, nil, []v1.UserRole{v1.SelfReadRole}},
		{"no access, another role stored", []string{"self-read"}, []v1.UserRole{"ops"}, []v1.UserRole{v1.SelfReadRole, "ops"}},
		{"default stored", []string{"self-read"}, []v1.UserRole{v1.DefaultRole}, []v1.UserRole{v1.IsolatedUserRole}},
		{"default as the base", nil, nil, []v1.UserRole{v1.IsolatedUserRole}},
		{"a base role of the deployment", []string{"team-reader"}, []v1.UserRole{"ops"}, []v1.UserRole{"ops", v1.IsolatedUserRole}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			externalState.Store(&externalAuth{mappings: []commonconfig.AuthGroupMapping{agents}})
			viper.Set("users.base_roles", tt.base)
			t.Cleanup(func() { externalState.Store(nil); viper.Set("users.base_roles", nil) })
			user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: v1.UserSpec{Roles: tt.stored}}
			ctx := WithoutIdentity(context.Background(), "u")
			once := extauth.ApplyOverlay(ctx, user)
			require.ElementsMatch(t, tt.want, once.Spec.Roles)
			require.ElementsMatch(t, tt.want, extauth.ApplyOverlay(ctx, once).Spec.Roles, "applied twice")
		})
	}
}

// Unknown groups leave a user what both the user's own roles and the isolated user role grant: all of the latter to a user
// with the default role, and no workloads to one whose base role reads nodes only.
func TestUnknownGroupsGrantNoMoreThanTheOwnRoles(t *testing.T) {
	user := func(name string, roles ...v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: roles,
			Resources: map[string][]string{common.UserWorkspaces: {"ws"}}}}
	}
	nodes := &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: "node-reader"}, Rules: []v1.PolicyRule{{Resources: []string{"node"},
		GrantedUsers: []string{GrantedWorkspaceUser}, Verbs: []v1.RoleVerb{v1.GetVerb}}}}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	access := &AccessController{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).
		WithObjects(nodes, user("member", v1.DefaultRole), user("reader", "node-reader"), user("isolated", v1.IsolatedUserRole)).Build()}
	externalState.Store(&externalAuth{mappings: []commonconfig.AuthGroupMapping{{Group: "agents", Roles: []string{string(v1.IsolatedUserRole)}}}})
	t.Cleanup(func() { externalState.Store(nil); viper.Set("users.base_roles", nil) })
	allowed := func(ctx context.Context, id, owner, kind string, verb v1.RoleVerb) bool {
		in := AccessInput{Context: ctx, UserId: id, ResourceKind: kind, ResourceOwner: owner, Verb: verb, Workspaces: []string{"ws"}}
		ok, err := access.Allowed(in)
		require.NoError(t, err)
		require.Equal(t, ok, access.Authorize(in) == nil)
		return ok
	}

	for _, kind := range []string{v1.WorkloadKind, "workload/low-priority", "workload/med-priority", "workload/high-priority",
		WorkloadPrivilegedKind, WorkloadCICDPrivilegedKind, v1.WorkspaceKind, v1.NodeKind, v1.ClusterKind, v1.NodeFlavorKind,
		v1.UserKind, "secret", v1.OpsJobKind, DownloadKind, DumpLogKind, PreflightKind, v1.ModelKind, "publickey", "apikeys"} {
		for _, verb := range []v1.RoleVerb{v1.GetVerb, v1.ListVerb, v1.CreateVerb, v1.UpdateVerb, v1.DeleteVerb, v1.ResumeVerb} {
			for _, own := range []bool{true, false} {
				owner := map[string]string{"member": "somebody", "isolated": "somebody"}
				if own {
					owner = map[string]string{"member": "member", "isolated": "isolated"}
				}
				require.Equal(t, allowed(t.Context(), "isolated", owner["isolated"], kind, verb),
					allowed(WithoutIdentity(t.Context(), "member"), "member", owner["member"], kind, verb), "%s %s, own: %t", verb, kind, own)
			}
		}
	}

	viper.Set("users.base_roles", []string{"node-reader"})
	ctx := WithoutIdentity(t.Context(), "reader")
	require.True(t, allowed(t.Context(), "reader", "", v1.NodeKind, v1.GetVerb))
	require.True(t, allowed(ctx, "reader", "", v1.NodeKind, v1.GetVerb))
	require.False(t, allowed(ctx, "reader", "reader", v1.WorkloadKind, v1.CreateVerb))
	require.False(t, allowed(ctx, "reader", "reader", v1.WorkloadKind, v1.UpdateVerb))
}

// A group that isolates, known or not, takes access away and gives none to a user of a built-in credential. What such a
// user has by another role stays, and their workloads are those of an isolated user.
func TestIsolationGivesABuiltinCredentialNoAccess(t *testing.T) {
	agents := commonconfig.AuthGroupMapping{Group: "agents", Roles: []string{string(v1.IsolatedUserRole)}}
	role := func(name string, resource, granted string, verbs ...v1.RoleVerb) *v1.Role {
		return &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: []v1.PolicyRule{{Resources: []string{resource},
			GrantedUsers: []string{granted}, Verbs: verbs}}}
	}
	for _, tt := range []struct {
		name     string
		base     string
		stored   []v1.UserRole
		recorded []string
		noAccess bool
	}{
		{"self-read, recorded in the group", "self-read", nil, []string{"agents"}, true},
		{"self-read, nothing recorded", "self-read", nil, nil, true},
		{"another role that reads the own record only", "own-record", nil, nil, true},
		{"a base role that does not exist", "absent", nil, nil, true},
		{"self-read and a role with access", "self-read", []v1.UserRole{"ops"}, nil, false},
		{"a base role with access", "ops", nil, []string{"agents"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: v1.UserSpec{Roles: tt.stored}}
			if tt.recorded != nil {
				identity.RecordGroups(user, tt.recorded)
			}
			scheme := runtime.NewScheme()
			require.NoError(t, v1.AddToScheme(scheme))
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(user, role("self-read", "user", GrantedOwner, v1.GetVerb),
				role("own-record", "user", GrantedOwner, v1.GetVerb), role("ops", "workload", GrantedWorkspaceUser, v1.CreateVerb),
				role(string(v1.IsolatedUserRole), "workload", GrantedWorkspaceUser, v1.CreateVerb)).Build()
			externalState.Store(&externalAuth{mappings: []commonconfig.AuthGroupMapping{agents}, client: cli})
			viper.Set("auth.scim.enabled", true)
			viper.Set("users.base_roles", []string{tt.base})
			t.Cleanup(func() {
				externalState.Store(nil)
				viper.Set("auth.scim.enabled", nil)
				viper.Set("users.base_roles", nil)
			})
			ctx := WithoutIdentity(context.Background(), "u")
			noAccess, _, err := userHoldsNoAccess(ctx, "u")
			require.NoError(t, err)
			require.Equal(t, tt.noAccess, noAccess)
			require.True(t, IsIsolated(ctx, user), "the workloads of the user")
		})
	}
}

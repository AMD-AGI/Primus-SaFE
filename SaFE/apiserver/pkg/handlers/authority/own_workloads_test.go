/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// Whose workloads a user may read follows from the rules of their roles, whatever the roles are called, and from the
// workspaces they manage.
func TestWorkloadScopeFollowsTheRules(t *testing.T) {
	custom := func(name string, granted []string, verbs ...v1.RoleVerb) *v1.Role {
		return &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: name},
			Rules: []v1.PolicyRule{{Resources: []string{"workload"}, GrantedUsers: granted, Verbs: verbs}}}
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).WithObjects(
		custom("own", []string{authority.GrantedOwner}, v1.AllVerb),
		custom("creator", []string{authority.GrantedWorkspaceUser}, v1.CreateVerb),
		custom("reader", []string{authority.GrantedWorkspaceUser}, v1.GetVerb),
		custom("everybody", nil, v1.AllVerb))
	cases := map[string]struct {
		roles   []v1.UserRole
		managed []string
		limited bool
	}{
		"isolated":              {[]v1.UserRole{v1.IsolatedUserRole}, nil, true},
		"isolated-manager":      {[]v1.UserRole{v1.IsolatedUserRole}, []string{"managed"}, true},
		"self-read-manager":     {[]v1.UserRole{v1.SelfReadRole}, []string{"managed"}, false},
		"default":               {[]v1.UserRole{v1.DefaultRole}, nil, false},
		"admin":                 {[]v1.UserRole{v1.SystemAdminRole}, nil, false},
		"readonly":              {[]v1.UserRole{v1.SystemAdminReadonlyRole}, nil, false},
		"custom-own":            {[]v1.UserRole{"own"}, nil, true},
		"custom-creator":        {[]v1.UserRole{"own", "creator"}, nil, true},
		"custom-reader":         {[]v1.UserRole{"own", "reader"}, nil, false},
		"custom-everybody":      {[]v1.UserRole{"everybody"}, nil, false},
		"a-role-that-is-absent": {[]v1.UserRole{"absent"}, nil, true},
	}
	for name, tt := range cases {
		builder = builder.WithObjects(&v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: tt.roles,
			Resources: map[string][]string{common.UserManagedWorkspaces: tt.managed}}})
	}
	access := &authority.AccessController{Client: builder.Build()}
	request := func(user string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Set(common.UserId, user)
		return c
	}
	for name, tt := range cases {
		scope, err := access.WorkloadScope(request(name))
		require.NoError(t, err)
		want := ""
		if tt.limited {
			want = name
		}
		for _, workspace := range []string{"", "other"} {
			require.Equal(t, want, scope.OwnOnly(workspace), "%s in %q", name, workspace)
			require.True(t, scope.Includes(name, workspace), name)
			require.Equal(t, !tt.limited, scope.Includes("somebody", workspace), name)
			require.Equal(t, !tt.limited, scope.Includes("", workspace), "%s, a workload without an owner", name)
		}
		if len(tt.managed) > 0 {
			require.Empty(t, scope.OwnOnly("managed"), name)
			require.True(t, scope.Includes("somebody", "managed"), name)
		}
	}
	_, err := access.WorkloadScope(request("gone"))
	require.Error(t, err)
}

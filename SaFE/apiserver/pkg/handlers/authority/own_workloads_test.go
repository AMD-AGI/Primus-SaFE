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

// Whether a user reads the own workloads only follows from the rules of the user's roles, whatever these are called.
func TestOwnWorkloadsOnlyFollowsTheRules(t *testing.T) {
	custom := func(name string, granted []string, verb v1.RoleVerb) *v1.Role {
		return &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: name},
			Rules: []v1.PolicyRule{{Resources: []string{"workload"}, GrantedUsers: granted, Verbs: []v1.RoleVerb{verb}}}}
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(authtest.ChartRoles(t)...).WithObjects(
		custom("own", []string{authority.GrantedOwner}, v1.AllVerb),
		custom("creator", []string{authority.GrantedWorkspaceUser}, v1.CreateVerb),
		custom("reader", []string{authority.GrantedWorkspaceUser}, v1.GetVerb),
		custom("everybody", nil, v1.AllVerb))
	cases := map[string]struct {
		roles []v1.UserRole
		own   bool
	}{
		"isolated":         {[]v1.UserRole{v1.IsolatedUserRole}, true},
		"default":          {[]v1.UserRole{v1.DefaultRole}, false},
		"self-read":        {[]v1.UserRole{v1.SelfReadRole}, false},
		"admin":            {[]v1.UserRole{v1.SystemAdminRole}, false},
		"readonly":         {[]v1.UserRole{v1.SystemAdminReadonlyRole}, false},
		"custom-own":       {[]v1.UserRole{"own"}, true},
		"custom-creator":   {[]v1.UserRole{"own", "creator"}, true},
		"custom-reader":    {[]v1.UserRole{"own", "reader"}, false},
		"custom-everybody": {[]v1.UserRole{"everybody"}, false},
	}
	for name, tt := range cases {
		builder = builder.WithObjects(&v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{Roles: tt.roles}})
	}
	own := func(access *authority.AccessController, user string) (string, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Set(common.UserId, user)
		return access.OwnWorkloadsOnly(c)
	}
	access := &authority.AccessController{Client: builder.Build()}
	for name, tt := range cases {
		want := ""
		if tt.own {
			want = name
		}
		got, err := own(access, name)
		require.NoError(t, err)
		require.Equal(t, want, got, name)
	}
	_, err := own(access, "gone")
	require.Error(t, err)

	// Before the chart that has the role is installed.
	bare := &authority.AccessController{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1.User{ObjectMeta: metav1.ObjectMeta{Name: "isolated"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.IsolatedUserRole}}}).Build()}
	got, err := own(bare, "isolated")
	require.NoError(t, err)
	require.Equal(t, "isolated", got)
}

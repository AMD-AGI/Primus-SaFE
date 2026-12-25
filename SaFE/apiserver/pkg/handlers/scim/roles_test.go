/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scim

import (
	"slices"
	"testing"

	"github.com/spf13/viper"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// TestApplyMappedRolesDropsRolesTheNewGroupsDoNotGrant checks that a role some mapping can grant
// is removed when the new groups do not grant it, and that a role no mapping grants stays.
func TestApplyMappedRolesDropsRolesTheNewGroupsDoNotGrant(t *testing.T) {
	viper.Set("auth.group_mappings", []map[string]any{
		{"group": "leads", "roles": []string{"workspace-admin"}},
	})
	t.Cleanup(func() { viper.Set("auth.group_mappings", nil) })

	user := &v1.User{Spec: v1.UserSpec{Roles: []v1.UserRole{"workspace-admin", "default"}}}
	changed, err := applyMappedRoles(user, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("roles did not change")
	}
	if len(user.Spec.Roles) != 1 || user.Spec.Roles[0] != "default" {
		t.Fatalf("roles %v, want [default]", user.Spec.Roles)
	}
}

// TestApplyMappedRolesOfAnIsolatedUser checks that the group isolated-user of the identity service gives the user the role
// of the same name, and takes it back, without a configured mapping.
func TestApplyMappedRolesOfAnIsolatedUser(t *testing.T) {
	user := &v1.User{Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}
	for _, step := range []struct {
		groups []string
		want   []v1.UserRole
	}{
		{[]string{"isolated-user"}, []v1.UserRole{v1.DefaultRole, v1.IsolatedUserRole}},
		{[]string{}, []v1.UserRole{v1.DefaultRole}},
	} {
		if changed, err := applyMappedRoles(user, step.groups); err != nil || !changed {
			t.Fatalf("groups %v: changed %v, %v", step.groups, changed, err)
		}
		if !slices.Equal(user.Spec.Roles, step.want) {
			t.Fatalf("groups %v: roles %v, want %v", step.groups, user.Spec.Roles, step.want)
		}
	}
}

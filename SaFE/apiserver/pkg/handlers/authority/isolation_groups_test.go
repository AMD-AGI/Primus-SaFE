/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/identity"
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
			externalState.Store(&externalAuth{mappings: tt.mappings})
			viper.Set("auth.scim.enabled", tt.scim)
			t.Cleanup(func() { externalState.Store(nil); viper.Set("auth.scim.enabled", nil) })
			user := record(tt.groups)
			ctx := WithRecordedGroups(context.Background(), user)
			require.Equal(t, tt.want, IsIsolated(ctx, user))
			if tt.want {
				require.Equal(t, []v1.UserRole{v1.IsolatedUserRole}, extauth.ApplyOverlay(ctx, user).Spec.Roles)
			}
			builtin := WithoutIdentity(context.Background(), user.Name)
			isolates := len(tt.mappings) > 1 || tt.mappings[0].Group == "agents"
			require.Equal(t, isolates, IsIsolated(builtin, user), "a built-in credential, which carries no groups")
		})
	}
}

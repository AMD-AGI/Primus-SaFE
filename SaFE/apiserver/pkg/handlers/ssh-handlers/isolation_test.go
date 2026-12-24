/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ssh_handlers

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
)

// An isolated user opens a session in their own workload on every path when it has no node paths, and on none when it was
// created before the user was isolated.
func TestIsolatedUserSessions(t *testing.T) {
	setAuthMode(t, "external")
	for _, path := range authPaths {
		for _, isolated := range []bool{true, false} {
			f := newAuthFixture(t)
			owner := &v1.User{}
			require.NoError(t, f.h.Get(t.Context(), clientKey("owner"), owner))
			owner.Spec.Roles = []v1.UserRole{v1.IsolatedUserRole}
			require.NoError(t, f.h.Update(t.Context(), owner))
			role := &v1.Role{Rules: []v1.PolicyRule{{Resources: []string{authority.AllResource}, Verbs: []v1.RoleVerb{v1.GetVerb},
				GrantedUsers: []string{authority.GrantedOwner}}}}
			role.Name = string(v1.IsolatedUserRole)
			require.NoError(t, f.h.Create(t.Context(), role))
			if isolated {
				w := &v1.Workload{}
				require.NoError(t, f.h.Get(t.Context(), clientKey("wl-1"), w))
				v1.SetAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
				require.NoError(t, f.h.Update(t.Context(), w))
			}
			reached, _ := path.run(t, f, authCase{user: "owner", identity: "builtin"}, "external")
			require.Equal(t, isolated, reached, path.name)
		}
	}
}

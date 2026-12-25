/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ssh_handlers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
)

// A web shell opened with an API key that has directories reaches only a workload that mounts no more than these, also
// for the owner of the workload, and in it no Pod of an earlier run. A key without directories is not limited.
func TestWebShellWithKeyDirectories(t *testing.T) {
	setAuthMode(t, "external")
	dirs := []extauth.KeyDirectory{{Workspace: authTestWorkspace, Path: "/shared/agent"}}
	for _, tt := range []struct {
		name        string
		dirs        []extauth.KeyDirectory
		storage     string
		hostpath    []string
		resumed     bool
		wantReached bool
	}{
		{"within the directories", dirs, "false", []string{"/shared/agent"}, false, true},
		{"a pod of an earlier run", dirs, "false", []string{"/shared/agent"}, true, false},
		{"workspace storage", dirs, "true", nil, false, false},
		{"another directory", dirs, "false", []string{"/shared/other"}, false, false},
		{"a key without directories", nil, "true", []string{"/shared/other"}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newAuthFixture(t)
			w := &v1.Workload{}
			require.NoError(t, f.h.Get(t.Context(), clientKey("wl-1"), w))
			v1.SetAnnotation(w, v1.UseWorkspaceStorageAnnotation, tt.storage)
			v1.SetAnnotation(w, v1.WorkloadDirectoryKeyAnnotation, v1.TrueStr)
			w.Spec.Hostpath = tt.hostpath
			if tt.resumed {
				w.CreationTimestamp = metav1.Now()
			}
			require.NoError(t, f.h.Update(t.Context(), w))
			f.requestContext = func(ctx context.Context) context.Context { return extauth.WithKeyDirectories(ctx, tt.dirs) }
			reached, _ := authPaths[0].run(t, f, authCase{user: "owner", identity: "builtin"}, "external")
			require.Equal(t, tt.wantReached, reached)
		})
	}
}

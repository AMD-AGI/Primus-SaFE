/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ssh_handlers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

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
		podUid      string
		wantReached bool
	}{
		{"within the directories", dirs, "false", []string{"/shared/agent"}, "uid-1", true},
		{"a pod without the UID", dirs, "false", []string{"/shared/agent"}, "", false},
		{"a pod of an earlier run", dirs, "false", []string{"/shared/agent"}, "uid-0", false},
		{"workspace storage", dirs, "true", nil, "uid-1", false},
		{"another directory", dirs, "false", []string{"/shared/other"}, "uid-1", false},
		{"a key without directories", nil, "true", []string{"/shared/other"}, "uid-0", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newAuthFixture(t)
			f.podUid = tt.podUid
			w := &v1.Workload{}
			require.NoError(t, f.h.Get(t.Context(), clientKey("wl-1"), w))
			v1.SetAnnotation(w, v1.UseWorkspaceStorageAnnotation, tt.storage)
			v1.SetAnnotation(w, v1.WorkloadDirectoryKeyAnnotation, v1.TrueStr)
			w.Spec.Hostpath = tt.hostpath
			require.NoError(t, f.h.Update(t.Context(), w))
			f.requestContext = func(ctx context.Context) context.Context { return extauth.WithKeyDirectories(ctx, tt.dirs) }
			reached, _ := authPaths[0].run(t, f, authCase{user: "owner", identity: "builtin"}, "external")
			require.Equal(t, tt.wantReached, reached)
		})
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// dirWorkload is a workload of the kind in ws-a with the annotations and hostpath entries.
func dirWorkload(kind string, annotations map[string]string, hostpath ...string) *v1.Workload {
	return &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w", Annotations: annotations},
		Spec: v1.WorkloadSpec{Workspace: "ws-a", Hostpath: hostpath,
			GroupVersionKind: v1.GroupVersionKind{Kind: kind, Version: common.DefaultVersion}},
	}
}

// withSecret adds a secret of the type to the workload.
func withSecret(w *v1.Workload, secretType v1.SecretType) *v1.Workload {
	w.Spec.Secrets = []v1.SecretEntity{{Id: "s1", Type: secretType}}
	return w
}

// What an existing workload may have for a key with directories to work with it. A path below a directory is refused: a
// workload of the key could have made it a symlink.
func TestCheckKeyDirectories(t *testing.T) {
	ctx := extauth.WithKeyDirectories(context.Background(), []extauth.KeyDirectory{
		{Workspace: "ws-a", Path: "/shared/models", ReadOnly: true},
		{Workspace: "ws-a", Path: "/shared/runs"},
		{Workspace: "ws-b", Path: "/data"},
	})
	with := func(key, value string) map[string]string {
		return map[string]string{v1.UseWorkspaceStorageAnnotation: "false", v1.WorkloadDirectoryKeyAnnotation: v1.TrueStr, key: value}
	}
	off := with(v1.UseWorkspaceStorageAnnotation, "false")
	job := common.PytorchJobKind
	for _, tt := range []struct {
		name     string
		workload *v1.Workload
		refusal  string
	}{
		{"no mount", dirWorkload(job, off), ""},
		{"a writable directory", dirWorkload(job, off, "/shared/runs"), ""},
		{"below a directory", dirWorkload(job, off, "/shared/runs/link"), "may not mount /shared/runs/link"},
		{"created without such a key", dirWorkload(job, map[string]string{v1.UseWorkspaceStorageAnnotation: "false"}), "not created with such a key"},
		{"the workload of an isolated user", dirWorkload(job, map[string]string{v1.UseWorkspaceStorageAnnotation: "false", v1.WorkloadNodeVolumesOffAnnotation: v1.TrueStr}), "not created with such a key"},
		{"an image pull secret", withSecret(dirWorkload(job, off), v1.SecretImage), ""},
		{"a general secret", withSecret(dirWorkload(job, off), v1.SecretGeneral), "secret"},
		{"a secret of unknown type", withSecret(dirWorkload(job, off), ""), "secret"},
		{"a kind whose Pods read the other Pods", dirWorkload(common.MonarchJob, off), common.MonarchJob},
		{"a read-only directory mounted read-only", dirWorkload(job, with(v1.WorkloadHostPathReadOnlyAnnotation, `["/shared/models"]`), "/shared/models/"), ""},
		{"a read-only directory mounted read-write", dirWorkload(job, off, "/shared/models"), "read-write"},
		{"a directory of another workspace", dirWorkload(job, off, "/data"), "may not mount /data"},
		{"a relative path", dirWorkload(job, off, "shared/runs"), "may not mount"},
		{"storage not stated", dirWorkload(job, nil), "useWorkspaceStorage"},
		{"storage on", dirWorkload(job, map[string]string{v1.UseWorkspaceStorageAnnotation: v1.TrueStr}), "useWorkspaceStorage"},
		{"privileged", dirWorkload(job, with(v1.WorkloadPrivilegedAnnotation, v1.TrueStr)), "privileged"},
		{"Docker in Pod", dirWorkload(job, with(v1.WorkloadDockerInPodAnnotation, v1.TrueStr)), "Docker in Pod"},
		{"a runner", dirWorkload(common.CICDGithubRunnerKind, off), common.CICDGithubRunnerKind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckKeyDirectories(ctx, tt.workload)
			if tt.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.True(t, commonerrors.IsForbidden(err), "%v", err)
			require.Contains(t, err.Error(), tt.refusal)
			require.NoError(t, CheckKeyDirectories(context.Background(), tt.workload), "without such a key")
		})
	}
}

// A new workload gets the read-only mark, no node paths and workspace storage off from the key, and loses the marks a
// request may not set.
func TestLimitToKeyDirectories(t *testing.T) {
	ctx := extauth.WithKeyDirectories(context.Background(), []extauth.KeyDirectory{
		{Workspace: "ws-a", Path: "/shared/models", ReadOnly: true}, {Workspace: "ws-a", Path: "/shared/runs"}})
	w := dirWorkload(common.PytorchJobKind, nil, "/shared/models/", "/shared/runs")
	require.NoError(t, LimitToKeyDirectories(ctx, w))
	require.Equal(t, "false", v1.GetAnnotation(w, v1.UseWorkspaceStorageAnnotation))
	require.True(t, v1.IsReadOnlyHostPath(w, "/shared/models"))
	require.False(t, v1.IsReadOnlyHostPath(w, "/shared/runs"))
	require.True(t, v1.IsNodeVolumesOff(w))
	require.Equal(t, v1.TrueStr, v1.GetAnnotation(w, v1.WorkloadDirectoryKeyAnnotation))

	require.NoError(t, LimitToKeyDirectories(context.Background(), w))
	require.False(t, v1.HasAnnotation(w, v1.WorkloadHostPathReadOnlyAnnotation))
	require.False(t, v1.HasAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation))
	require.False(t, v1.HasAnnotation(w, v1.WorkloadDirectoryKeyAnnotation))
	require.Error(t, LimitToKeyDirectories(ctx, dirWorkload(common.PytorchJobKind, nil, "/shared")))
}

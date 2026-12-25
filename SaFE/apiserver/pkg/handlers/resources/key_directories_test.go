/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// testKeyDirectories are a writable and a read-only directory in hpWorkspace, and a directory of another workspace.
var testKeyDirectories = []extauth.KeyDirectory{
	{Workspace: hpWorkspace, Path: "/shared_nfs/agent"},
	{Workspace: hpWorkspace, Path: "/shared_nfs/models", ReadOnly: true},
	{Workspace: hpOther, Path: "/shared_nfs/elsewhere"},
}

// keyRequest is a request of hpMember, an important user, with an API key limited to dirs (none: not limited).
func keyRequest(t *testing.T, dirs []extauth.KeyDirectory, method string, fields map[string]any) *gin.Context {
	t.Helper()
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	r := httptest.NewRequest(method, "/api/v1/workloads", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	c.Request = r.WithContext(extauth.WithKeyDirectories(r.Context(), dirs))
	c.Set(common.UserId, hpMember)
	return c
}

// dirWorkload is the body of a create in hpWorkspace with the extra fields.
func dirWorkload(extra map[string]any) map[string]any {
	fields := map[string]any{
		"displayName": "kd", "workspaceId": hpWorkspace, "images": []string{"img"}, "entryPoints": []string{"sleep"},
		"groupVersionKind":    map[string]string{"version": "v1", "kind": common.PytorchJobKind},
		"resources":           []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
		"useWorkspaceStorage": false,
	}
	for k, v := range extra {
		fields[k] = v
	}
	return fields
}

func (f *hostPathFixture) stored(t *testing.T, res any) *v1.Workload {
	t.Helper()
	w := &v1.Workload{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: res.(*view.CreateWorkloadResponse).WorkloadId}, w))
	return w
}

// A workload created with an API key that has directories mounts only these, and a read-only one read-only. A path
// below one is refused, because a workload that writes the directory can make it a symlink. What would reach more is refused, also when the user holds the grant for it.
func TestCreateWorkloadWithKeyDirectories(t *testing.T) {
	kind := func(k string) map[string]string { return map[string]string{"version": "v1", "kind": k} }
	for _, tt := range []struct {
		name     string
		extra    map[string]any
		readOnly []string
		refusal  string
	}{
		{"no mount", nil, nil, ""},
		{"a directory", map[string]any{"hostpath": []string{"/shared_nfs/agent"}}, nil, ""},
		{"a directory with a trailing slash", map[string]any{"hostpath": []string{"/shared_nfs/agent/"}}, nil, ""},
		{"below one, which a symlink could lead elsewhere", map[string]any{"hostpath": []string{"/shared_nfs/agent/link"}}, nil, "/shared_nfs/agent/link"},
		{"a read-only one next to a writable one", map[string]any{"hostpath": []string{"/shared_nfs/agent", "/shared_nfs/models/"}}, []string{"/shared_nfs/models"}, ""},
		{"workspace storage", map[string]any{"useWorkspaceStorage": true}, nil, "useWorkspaceStorage"},
		{"workspace storage by default", map[string]any{"useWorkspaceStorage": nil}, nil, "useWorkspaceStorage"},
		{"the parent", map[string]any{"hostpath": []string{"/shared_nfs"}}, nil, "/shared_nfs"},
		{"a name with the same start", map[string]any{"hostpath": []string{"/shared_nfs/agent2"}}, nil, "/shared_nfs/agent2"},
		{"out of one by dot-dot", map[string]any{"hostpath": []string{"/shared_nfs/agent/../secret"}}, nil, "/shared_nfs/agent/../secret"},
		{"one by dot-dot", map[string]any{"hostpath": []string{"/shared_nfs/agent/link/.."}}, nil, "/shared_nfs/agent/link/.."},
		{"a directory of another workspace", map[string]any{"hostpath": []string{"/shared_nfs/elsewhere"}}, nil, "/shared_nfs/elsewhere"},
		{"one allowed and one not", map[string]any{"hostpath": []string{"/shared_nfs/agent", "/etc"}}, nil, "/etc"},
		{"privileged", map[string]any{"privileged": true}, nil, "privileged"},
		{"Docker in Pod", map[string]any{"dockerInPod": true}, nil, "Docker"},
		{"a kind that runs privileged containers", map[string]any{"groupVersionKind": kind(common.UnifiedJobKind)}, nil, common.UnifiedJobKind},
		{"a runner", map[string]any{"groupVersionKind": kind(common.CICDEphemeralRunnerKind)}, nil, common.CICDEphemeralRunnerKind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newHostPathFixture(t)
			res, err := f.h.createWorkload(keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(tt.extra)))
			if tt.refusal != "" {
				require.True(t, commonerrors.IsForbidden(err), "%v", err)
				require.Contains(t, err.Error(), tt.refusal)
				require.Contains(t, err.Error(), "API key")
				require.Zero(t, f.workloadCount(t))
				return
			}
			require.NoError(t, err)
			w := f.stored(t, res)
			require.False(t, v1.IsEnableWorkspaceStorage(w))
			require.True(t, v1.IsNodeVolumesOff(w))
			got, err := v1.ReadOnlyHostPaths(w)
			require.NoError(t, err)
			require.Equal(t, tt.readOnly, got)
		})
	}
}

// Without directories a request is as before: nothing is refused, and no entry is marked read-only, also when the request
// asks for the mark.
func TestCreateWorkloadWithoutKeyDirectories(t *testing.T) {
	f := newHostPathFixture(t)
	res, err := f.h.createWorkload(keyRequest(t, nil, http.MethodPost, dirWorkload(map[string]any{
		"useWorkspaceStorage": true, "privileged": true, "hostpath": []string{"/shared_nfs", "/etc"},
		"annotations": map[string]string{v1.WorkloadHostPathReadOnlyAnnotation: `["/etc"]`}})))
	require.NoError(t, err)
	require.False(t, v1.HasAnnotation(f.stored(t, res), v1.WorkloadHostPathReadOnlyAnnotation))
}

// The preheat workloads of such a key mount no workspace storage either.
func TestPreheatWithKeyDirectories(t *testing.T) {
	f := newHostPathFixture(t)
	_, err := f.h.createWorkload(keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(map[string]any{"preheat": true})))
	require.NoError(t, err)
	list := &v1.WorkloadList{}
	require.NoError(t, f.cli.List(t.Context(), list))
	require.Len(t, list.Items, 2)
	for i := range list.Items {
		require.Equal(t, "false", v1.GetAnnotation(&list.Items[i], v1.UseWorkspaceStorageAnnotation), list.Items[i].Name)
	}
}

// A key with directories changes only a workload that mounts no more than the key may: what it puts into another one would
// run with that workload's mounts. A read-only directory that the workload mounts read-write is more.
func TestPatchWorkloadWithKeyDirectories(t *testing.T) {
	for _, tt := range []struct {
		name    string
		create  []extauth.KeyDirectory
		extra   map[string]any
		allowed bool
	}{
		{"created with the key", testKeyDirectories, map[string]any{"hostpath": []string{"/shared_nfs/agent", "/shared_nfs/models"}}, true},
		{"created without it, with the node paths of the template", nil, map[string]any{"hostpath": []string{"/shared_nfs/agent"}}, false},
		{"created without it, a read-only directory mounted read-write", nil, map[string]any{"hostpath": []string{"/shared_nfs/models"}}, false},
		{"with workspace storage", nil, map[string]any{"useWorkspaceStorage": true}, false},
		{"with another directory", nil, map[string]any{"hostpath": []string{"/shared_nfs/other"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newHostPathFixture(t)
			res, err := f.h.createWorkload(keyRequest(t, tt.create, http.MethodPost, dirWorkload(tt.extra)))
			require.NoError(t, err)
			name := f.stored(t, res).Name
			patch := func(dirs []extauth.KeyDirectory) error {
				c := keyRequest(t, dirs, http.MethodPatch, map[string]any{"env": map[string]string{"A": "b"}})
				c.Set(common.Name, name)
				_, err := f.h.patchWorkload(c)
				return err
			}
			if err = patch(testKeyDirectories); tt.allowed {
				require.NoError(t, err)
			} else {
				require.True(t, commonerrors.IsForbidden(err), "%v", err)
			}
			require.NoError(t, patch(nil), "the owner without a limited key")
		})
	}
}

// A workload that another credential gives a credential in its environment is closed to a key with directories, which could
// read it there. What such a key puts in itself, and other changes, leave the workload open to it.
func TestPatchedCredentialClosesAWorkloadToAKeyWithDirectories(t *testing.T) {
	f := newHostPathFixture(t)
	res, err := f.h.createWorkload(keyRequest(t, testKeyDirectories, http.MethodPost,
		dirWorkload(map[string]any{"env": map[string]string{"KEY_TOKEN": "k"}})))
	require.NoError(t, err)
	name := f.stored(t, res).Name
	patch := func(dirs []extauth.KeyDirectory, fields map[string]any) error {
		c := keyRequest(t, dirs, http.MethodPatch, fields)
		c.Set(common.Name, name)
		_, err := f.h.patchWorkload(c)
		return err
	}
	env := func(kv ...string) map[string]any {
		m := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return map[string]any{"env": m}
	}
	for _, step := range []struct {
		dirs   []extauth.KeyDirectory
		fields map[string]any
	}{
		{testKeyDirectories, env("KEY_TOKEN", "k2", "A", "b")},
		{nil, env("KEY_TOKEN", "k2", "A", "c")},
		{nil, map[string]any{"description": "d"}},
	} {
		require.NoError(t, patch(step.dirs, step.fields))
		require.NoError(t, patch(testKeyDirectories, map[string]any{"description": "of the key"}), "%v", step.fields)
	}
	// The admission webhook trims the name.
	require.NoError(t, patch(nil, env("KEY_TOKEN", "k2", "GH_PAT ", "o")))
	err = patch(testKeyDirectories, map[string]any{"entryPoints": []string{"env"}})
	require.True(t, commonerrors.IsForbidden(err), "%v", err)
	require.NoError(t, patch(nil, env()), "the owner without a limited key")
}

// A patch of a key with directories that meets another change is judged again by the workload it then finds.
func TestPatchRetryWithKeyDirectories(t *testing.T) {
	f := newHostPathFixture(t)
	res, err := f.h.createWorkload(keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(nil)))
	require.NoError(t, err)
	name := f.stored(t, res).Name
	patch := func(dirs []extauth.KeyDirectory, fields map[string]any) error {
		c := keyRequest(t, dirs, http.MethodPatch, fields)
		c.Set(common.Name, name)
		_, err := f.h.patchWorkload(c)
		return err
	}
	plain := f.h.Client
	meet := func(fields map[string]any) error {
		met := false
		f.h.Client = interceptor.NewClient(plain.(client.WithWatch), interceptor.Funcs{
			Update: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if !met {
					met = true
					require.NoError(t, patch(nil, fields))
				}
				return cli.Update(ctx, obj, opts...)
			}})
		return patch(testKeyDirectories, map[string]any{"entryPoints": []string{"env"}})
	}
	require.NoError(t, meet(map[string]any{"description": "d"}))
	err = meet(map[string]any{"env": map[string]string{"OWNER_TOKEN": "o"}, "entryPoints": []string{"sleep"}})
	require.True(t, commonerrors.IsForbidden(err), "%v", err)
	require.Equal(t, []string{"sleep"}, f.stored(t, res).Spec.EntryPoints)
}

// A resume is judged as a create.
func TestResumeWorkloadWithKeyDirectories(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	f := newHostPathFixture(t)
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Workload, error) {
		return &dbclient.Workload{WorkloadId: id, Workspace: hpWorkspace, UserId: sql.NullString{String: hpMember, Valid: true},
			UserName: sql.NullString{String: hpMember, Valid: true}}, nil
	}).AnyTimes()
	db.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	db.EXPECT().ArchiveWorkloadNodesForResume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	f.h.dbClient = db
	resume := func(id string, extra map[string]any) error {
		c := keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(extra))
		c.Set(common.Name, id)
		_, err := f.h.resumeWorkload(c)
		return err
	}
	require.NoError(t, resume("kd-in", map[string]any{"hostpath": []string{"/shared_nfs/agent"}}))
	require.True(t, commonerrors.IsForbidden(resume("kd-out", map[string]any{"hostpath": []string{"/shared_nfs"}})))
}

// A secret whose type the request does not state is judged by its real type.
func TestCreateWithKeyDirectoriesAndASecret(t *testing.T) {
	for secretType, allowed := range map[v1.SecretType]bool{v1.SecretImage: true, v1.SecretGeneral: false} {
		f := newHostPathFixture(t)
		f.h.clientSet = k8sfake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{v1.SecretTypeLabel: string(secretType), v1.UserIdLabel: hpMember}}})
		for _, stated := range []string{"", string(v1.SecretImage)} {
			_, err := f.h.createWorkload(keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(map[string]any{
				"secrets": []map[string]string{{"id": "s1", "type": stated}}})))
			require.Equal(t, allowed, err == nil, "%s stated as %q: %v", secretType, stated, err)
			if !allowed {
				require.True(t, commonerrors.IsForbidden(err), "%v", err)
				require.ErrorContains(t, err, "API key")
			}
		}
	}
}

// A key limited to directories does not read the credentials in the environment of a workload of its user, nor has them put
// into one it resumes, where it could read them.
func TestCredentialEnvIsHiddenFromAKeyWithDirectories(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	f := newHostPathFixture(t)
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Workload, error) {
		return &dbclient.Workload{WorkloadId: id, Workspace: hpWorkspace, GVK: `{"kind":"PyTorchJob","version":"v1"}`,
			UserId: sql.NullString{String: hpMember, Valid: true}, UserName: sql.NullString{String: hpMember, Valid: true},
			Env: sql.NullString{String: `{"WANDB_API_KEY":"the-stored-key","MODE":"old"}`, Valid: true}}, nil
	}).AnyTimes()
	db.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	db.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	db.EXPECT().ArchiveWorkloadNodesForResume(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	f.h.dbClient = db
	for _, dirs := range [][]extauth.KeyDirectory{testKeyDirectories, nil} {
		c := keyRequest(t, dirs, http.MethodGet, nil)
		c.Set(common.Name, "of-the-user")
		res, err := f.h.getWorkload(c)
		require.NoError(t, err)
		env := res.(*view.GetWorkloadResponse).Env
		require.Equal(t, "old", env["MODE"])
		require.Equal(t, dirs == nil, env["WANDB_API_KEY"] == "the-stored-key")
	}
	resume := func(id, value string) error {
		c := keyRequest(t, testKeyDirectories, http.MethodPost, dirWorkload(map[string]any{"env": map[string]string{"WANDB_API_KEY": value}}))
		c.Set(common.Name, id)
		_, err := f.h.resumeWorkload(c)
		return err
	}
	require.True(t, commonerrors.IsBadRequest(resume("hidden", RedactedEnvValue)))
	require.NoError(t, resume("own-value", "a-value-of-the-request"))
}

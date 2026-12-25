/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// A patch that meets a workload created again under the same id does not reach it: nobody authorized that one.
func TestPatchDoesNotReachAWorkloadCreatedAgain(t *testing.T) {
	f := newPrivilegedTemplateFixture(t)
	w, err := f.post(t, ptMember, common.PytorchJobKind)
	require.NoError(t, err)
	replaced := false
	f.h.Client = interceptor.NewClient(f.h.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if !replaced {
				replaced = true
				again := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: w.Name, UID: "another", Labels: w.Labels}, Spec: w.Spec}
				require.NoError(t, cli.Delete(ctx, w.DeepCopy()))
				require.NoError(t, cli.Create(ctx, again))
				return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, w.Name, errors.New("changed"))
			}
			return cli.Update(ctx, obj, opts...)
		}})
	err = f.patchBody(t, ptMember, w.Name, `{"description":"x"}`)
	require.True(t, commonerrors.IsNotFound(err), "%v", err)
	got := &v1.Workload{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: w.Name}, got))
	require.NotEqual(t, "x", v1.GetDescription(got))
}

// The record of a workload, with its logs and events, goes to a workload created with its id. The id is refused in another
// workspace, and to an owner who may not read the recorded workload or cannot be looked up, whoever creates the new one.
func TestChosenWorkloadIdOfARecordedWorkload(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	for _, tt := range []struct {
		name, user, owner, recorded, workspace string
		allowed                                bool
	}{
		{"no record", ptMember, "", "", "", true},
		{"the own one", ptMember, "", ptMember, ptWorkspace, true},
		{"the own one of another workspace", ptOtherManager, "", ptOtherManager, ptOther, false},
		{"one of the workspace, which the user reads", ptMember, "", ptManager, ptWorkspace, true},
		{"one of another workspace", ptMember, "", ptOtherManager, ptOther, false},
		{"one the user reads by its name", "named", "", ptManager, ptWorkspace, true},
		{"one the user does not read", "creator", "", ptManager, ptWorkspace, false},
		{"by an administrator for a member", ptAdmin, ptMember, ptManager, ptWorkspace, true},
		{"by an administrator for a user outside the workspace", ptAdmin, "outsider", ptMember, ptWorkspace, false},
		{"by an administrator for the owner of the record", ptAdmin, "gone", "gone", ptWorkspace, true},
		{"by an administrator for an owner who cannot be looked up", ptAdmin, "gone", ptMember, ptWorkspace, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newPrivilegedTemplateFixture(t)
			require.NoError(t, f.cli.Create(t.Context(), &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "outsider"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}))
			for name, roles := range map[string][]v1.UserRole{"creator": {"creator"}, "named": {"creator", "named"}} {
				require.NoError(t, f.cli.Create(t.Context(), &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.UserSpec{
					Roles: roles, Resources: map[string][]string{common.UserWorkspaces: {ptWorkspace}}}}))
			}
			require.NoError(t, f.cli.Create(t.Context(), &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: "creator"}, Rules: []v1.PolicyRule{{
				Resources: []string{"workload", "workload/low-priority"}, GrantedUsers: []string{authority.GrantedWorkspaceUser}, Verbs: []v1.RoleVerb{v1.CreateVerb}}}}))
			require.NoError(t, f.cli.Create(t.Context(), &v1.Role{ObjectMeta: metav1.ObjectMeta{Name: "named"}, Rules: []v1.PolicyRule{{
				Resources: []string{"workload"}, GrantedUsers: []string{"train"}, Verbs: []v1.RoleVerb{v1.GetVerb}}}}))
			db := mockdb.NewMockInterface(gomock.NewController(t))
			db.EXPECT().GetWorkload(gomock.Any(), "train").DoAndReturn(func(context.Context, string) (*dbclient.Workload, error) {
				if tt.recorded == "" {
					return nil, commonerrors.NewNotFound(v1.WorkloadKind, "train")
				}
				return &dbclient.Workload{WorkloadId: "train", Workspace: tt.workspace, UserId: sql.NullString{String: tt.recorded, Valid: true}}, nil
			}).AnyTimes()
			f.h.dbClient = db
			fields := map[string]any{"displayName": "pt", "workloadId": "train", "workspaceId": ptWorkspace, "images": []string{"img"},
				"entryPoints": []string{"sleep"}, "groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
				"resources": []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}}}
			if tt.owner != "" {
				fields["userEntity"] = map[string]string{"id": tt.owner, "name": tt.owner}
			}
			body, err := json.Marshal(fields)
			require.NoError(t, err)
			_, err = f.h.createWorkload(f.ginContext(t, tt.user, http.MethodPost, string(body)))
			require.Equal(t, tt.allowed, err == nil, "%v", err)
			created := f.cli.Get(t.Context(), client.ObjectKey{Name: "train"}, &v1.Workload{})
			require.Equal(t, tt.allowed, created == nil, "%v", created)
		})
	}
}

// A refused id leaves nothing of the workload behind, such as the Secret made for a runner set, and a user who may not
// create the workload is told that and not that the id is taken.
func TestARefusedWorkloadIdLeavesNoSecret(t *testing.T) {
	for key, value := range map[string]string{"db.enable": "true", "cicd.enable": "true"} {
		commonconfig.SetValue(key, value)
		t.Cleanup(func() { commonconfig.UnsetValue(key) })
	}
	for user, kind := range map[string]string{ptManager: common.CICDScaleRunnerSetKind, "outsider": common.PytorchJobKind} {
		forbidden := user == "outsider"
		f := newPrivilegedTemplateFixture(t)
		clientSet := k8sfake.NewSimpleClientset()
		made := 0
		clientSet.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { made++; return false, nil, nil })
		f.h.clientSet = clientSet
		require.NoError(t, f.cli.Create(t.Context(), &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "outsider"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}))
		db := mockdb.NewMockInterface(gomock.NewController(t))
		db.EXPECT().GetWorkload(gomock.Any(), "runners").Return(&dbclient.Workload{WorkloadId: "runners", Workspace: ptOther}, nil).AnyTimes()
		f.h.dbClient = db
		body, err := json.Marshal(map[string]any{"displayName": "pt", "workloadId": "runners", "workspaceId": ptWorkspace,
			"groupVersionKind": map[string]string{"version": "v1", "kind": kind}, "images": []string{"img"}, "entryPoints": []string{"sleep"},
			"resources": []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
			"env":       map[string]string{common.GithubConfigUrl: "https://github.com/test/repo", GithubPAT: "test-token"}})
		require.NoError(t, err)
		_, err = f.h.createWorkload(f.ginContext(t, user, http.MethodPost, string(body)))
		require.Equal(t, forbidden, commonerrors.IsForbidden(err), "%s: %v", user, err)
		require.Equal(t, !forbidden, commonerrors.IsAlreadyExist(err), "%s: %v", user, err)
		require.Equal(t, !forbidden, made == 1, "%s: %d", user, made)
		secrets, err := clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		require.Empty(t, secrets.Items)
	}
}

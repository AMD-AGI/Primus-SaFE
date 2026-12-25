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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
)

const isolatedUser = "pt-isolated"

// newIsolatedFixture is newPrivilegedTemplateFixture with a member of ptWorkspace who holds the isolated user role.
func newIsolatedFixture(t *testing.T) *privilegedTemplateFixture {
	t.Helper()
	f := newPrivilegedTemplateFixture(t)
	require.NoError(t, f.cli.Create(t.Context(), &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: isolatedUser, Labels: map[string]string{v1.UserIdLabel: isolatedUser},
			Annotations: map[string]string{v1.UserNameAnnotation: isolatedUser}},
		Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.IsolatedUserRole},
			Resources: map[string][]string{common.UserWorkspaces: {ptWorkspace}}},
	}))
	return f
}

// allowed reports whether the chart's roles let the user do verb on a workload of owner in ptWorkspace.
func (f *privilegedTemplateFixture) allowed(t *testing.T, user, owner, kind string, verb v1.RoleVerb) bool {
	t.Helper()
	ok, err := f.h.accessController.Allowed(authority.AccessInput{Context: context.Background(), ResourceKind: kind,
		ResourceOwner: owner, Verb: verb, Workspaces: []string{ptWorkspace}, UserId: user})
	require.NoError(t, err)
	return ok
}

// An isolated user works with their own workloads as a member does, and does nothing with the workload of another member:
// no details, no logs, no shell (get), no change.
func TestIsolatedUserRole(t *testing.T) {
	f := newIsolatedFixture(t)
	for _, verb := range []v1.RoleVerb{v1.GetVerb, v1.ListVerb, v1.UpdateVerb, v1.DeleteVerb, v1.ResumeVerb} {
		require.True(t, f.allowed(t, isolatedUser, isolatedUser, v1.WorkloadKind, verb), "own workload, %s", verb)
		require.False(t, f.allowed(t, isolatedUser, ptMember, v1.WorkloadKind, verb), "workload of another member, %s", verb)
	}
	require.True(t, f.allowed(t, ptMember, isolatedUser, v1.WorkloadKind, v1.GetVerb), "a member with the default role still reads it")
	require.True(t, f.allowed(t, isolatedUser, "", v1.WorkloadKind, v1.CreateVerb))
	for priority, want := range map[int]bool{common.LowPriorityInt: true, common.MedPriorityInt: true, common.HighPriorityInt: false} {
		require.Equal(t, want, f.allowed(t, isolatedUser, "", generatePriority(priority), v1.CreateVerb), "priority %d", priority)
	}
	for _, kind := range []string{authority.WorkloadPrivilegedKind, authority.WorkloadCICDPrivilegedKind} {
		require.False(t, f.allowed(t, isolatedUser, "", kind, v1.CreateVerb), kind)
	}
	require.False(t, f.allowed(t, isolatedUser, ptMember, v1.UserKind, v1.ListVerb), "the other users")
	require.True(t, f.allowed(t, isolatedUser, isolatedUser, v1.UserKind, v1.GetVerb), "the own account")
	require.False(t, f.allowed(t, isolatedUser, isolatedUser, v1.UserKind, v1.DeleteVerb), "the own account comes back without the role")
	require.True(t, f.allowed(t, isolatedUser, "", v1.WorkspaceKind, v1.GetVerb), "the workspace")
	// The public resources are those of the default role.
	// The ops jobs are the user's own, as the workloads are.
	for _, kind := range []string{v1.OpsJobKind, authority.DownloadKind, authority.DumpLogKind, authority.PreflightKind} {
		require.True(t, f.allowed(t, isolatedUser, isolatedUser, kind, v1.GetVerb), kind)
		require.True(t, f.allowed(t, isolatedUser, isolatedUser, kind, v1.DeleteVerb), kind)
		for _, verb := range []v1.RoleVerb{v1.GetVerb, v1.ListVerb, v1.CreateVerb, v1.DeleteVerb} {
			require.False(t, f.allowed(t, isolatedUser, ptMember, kind, verb), "%s %s", verb, kind)
		}
	}
	for _, kind := range []string{v1.WorkspaceKind, v1.NodeKind, v1.ClusterKind, v1.NodeFlavorKind, v1.NodeTemplateKind, v1.AddonKind,
		v1.AddOnTemplateKind, v1.AddonSuiteKind, v1.ModelKind, authority.ImageRegisterKind, authority.ImageImportKind} {
		for _, verb := range []v1.RoleVerb{v1.GetVerb, v1.ListVerb, v1.CreateVerb, v1.UpdateVerb, v1.DeleteVerb} {
			require.Equal(t, f.allowed(t, ptMember, "", kind, verb), f.allowed(t, isolatedUser, "", kind, verb), "%s %s", verb, kind)
		}
	}

	w, err := f.post(t, isolatedUser, common.PytorchJobKind)
	require.NoError(t, err)
	require.True(t, v1.IsNodeVolumesOff(w), "the node paths of the template")
	member, err := f.post(t, ptMember, common.PytorchJobKind)
	require.NoError(t, err)
	require.False(t, v1.IsNodeVolumesOff(member))
	commonconfig.SetValue("monarch.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("monarch.enable") })
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind, common.MonarchJob, common.InferaDeploymentKind, common.DynamoDeploymentKind} {
		_, err = f.post(t, isolatedUser, kind)
		require.True(t, commonerrors.IsForbidden(err), "%s runs privileged containers or reads the Pods of the workspace: %v", kind, err)
	}
}

// An important user who is isolated gets high priority and no privileged containers, which reach those of other users on
// the node.
func TestIsolatedImportantUser(t *testing.T) {
	f := newIsolatedFixture(t)
	for user, privileged := range map[string]bool{isolatedUser: false, ptMember: true} {
		u := &v1.User{}
		require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: user}, u))
		u.Spec.Resources[common.UserImportantWorkspaces] = []string{ptWorkspace}
		require.NoError(t, f.cli.Update(t.Context(), u))
		require.True(t, f.allowed(t, user, "", generatePriority(common.HighPriorityInt), v1.CreateVerb), user)
		require.Equal(t, privileged, f.allowed(t, user, "", authority.WorkloadPrivilegedKind, v1.CreateVerb), user)
		for _, field := range []string{"privileged", "dockerInPod"} {
			body, err := json.Marshal(map[string]any{"displayName": "pt", "workspaceId": ptWorkspace, "images": []string{"img"},
				"entryPoints": []string{"sleep"}, "groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
				"resources": []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}}, field: true})
			require.NoError(t, err)
			_, err = f.h.createWorkload(f.ginContext(t, user, http.MethodPost, string(body)))
			require.Equal(t, !privileged, commonerrors.IsForbidden(err), "%s, %s: %v", user, field, err)
		}
	}
}

// listQuery lists the workloads as user and returns the SQL condition of the query.
func (f *privilegedTemplateFixture) listQuery(t *testing.T, user, query string) (string, []any, error) {
	t.Helper()
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	var cond string
	var args []any
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().SelectWorkloadsForList(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, q sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.Workload, error) {
			var err error
			cond, args, err = q.ToSql()
			return nil, err
		}).AnyTimes()
	db.EXPECT().CountWorkloads(gomock.Any(), gomock.Any()).Return(0, nil).AnyTimes()
	db.EXPECT().GetWorkloadStatisticsByWorkloadIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	f.h.dbClient = db
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workloads?"+query, nil)
	c.Set(common.UserId, user)
	_, err := f.h.listWorkload(c)
	return cond, args, err
}

// The list of a workspace holds only the isolated user's own workloads, whichever user the request names; a member with
// the default role gets all of them, and a workspace the isolated user is no member of is refused.
func TestIsolatedUserListsOwnWorkloads(t *testing.T) {
	f := newIsolatedFixture(t)
	owner := dbclient.GetFieldTag(dbclient.GetWorkloadFieldTags(), "UserId")

	cond, args, err := f.listQuery(t, isolatedUser, "workspaceId="+ptWorkspace)
	require.NoError(t, err)
	require.Contains(t, cond, owner+" = ")
	require.Contains(t, args, any(isolatedUser))

	cond, args, err = f.listQuery(t, isolatedUser, "workspaceId="+ptWorkspace+"&userId="+ptMember)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(cond, owner+" = "), "both users are required, so nothing matches: %s", cond)
	require.Contains(t, args, any(isolatedUser))

	cond, _, err = f.listQuery(t, ptMember, "workspaceId="+ptWorkspace)
	require.NoError(t, err)
	require.NotContains(t, cond, owner+" = ")

	for _, query := range []string{"workspaceId=" + ptOther, ""} {
		_, _, err = f.listQuery(t, isolatedUser, query)
		require.True(t, commonerrors.IsForbidden(err), "%q: %v", query, err)
	}
}

// The details of a workload are refused to an isolated user who does not own it, in whichever workspace.
func TestIsolatedUserReadsOwnWorkload(t *testing.T) {
	f := newIsolatedFixture(t)
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Workload, error) {
		return &dbclient.Workload{WorkloadId: id, Workspace: ptWorkspace, UserId: sql.NullString{String: strings.TrimPrefix(id, "of-"), Valid: true}}, nil
	}).AnyTimes()
	f.h.dbClient = db
	for user, want := range map[string]bool{isolatedUser: true, ptMember: false} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workloads/of-"+user, nil)
		c.Set(common.UserId, isolatedUser)
		c.Set(common.Name, "of-"+user)
		_, err := f.h.getAndAuthWorkload(c)
		require.Equal(t, want, err == nil, "logs of the workload of %s: %v", user, err)
		if !want {
			_, err = f.h.getWorkload(c)
			require.True(t, commonerrors.IsForbidden(err), "details of the workload of %s: %v", user, err)
		}
	}
}

// An approved access request or a workspace granted by an administrator gives no default role to an isolated user, and the
// user counts as one who holds the workspace.
func TestIsolatedUserKeepsTheRoleWhenAWorkspaceIsGranted(t *testing.T) {
	f := newIsolatedFixture(t)
	require.NoError(t, f.h.grantWorkspaceAccess(t.Context(), isolatedUser, ptOther))
	user, err := f.h.getAdminUser(t.Context(), isolatedUser)
	require.NoError(t, err)
	require.Equal(t, []v1.UserRole{v1.IsolatedUserRole}, user.Spec.Roles)
	require.True(t, hasWorkspaceAccess(user, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: ptOther}}))
}

// An isolated user does not choose the id of a workload, because the events of a workload are found by the start of its id,
// and changes no workload that was created before the user was isolated.
func TestIsolatedUserWorkloadIdAndEarlierWorkloads(t *testing.T) {
	f := newIsolatedFixture(t)
	create := func(user, id string) error {
		body, err := json.Marshal(map[string]any{
			"displayName": "pt", "workloadId": id, "workspaceId": ptWorkspace, "images": []string{"img"}, "entryPoints": []string{"sleep"},
			"groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
			"resources":        []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
		})
		require.NoError(t, err)
		_, err = f.h.createWorkload(f.ginContext(t, user, http.MethodPost, string(body)))
		return err
	}
	err := create(isolatedUser, "train")
	require.True(t, commonerrors.IsForbidden(err), "%v", err)
	require.ErrorContains(t, err, "workloadId")
	require.NoError(t, create(ptMember, "train"))

	w, err := f.post(t, isolatedUser, common.PytorchJobKind)
	require.NoError(t, err)
	require.NoError(t, f.patchBody(t, isolatedUser, w.Name, `{"description":"x"}`))
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKeyFromObject(w), w))
	v1.RemoveAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation)
	require.NoError(t, f.cli.Update(t.Context(), w))
	err = f.patchBody(t, isolatedUser, w.Name, `{"description":"y"}`)
	require.True(t, commonerrors.IsForbidden(err), "%v", err)
}

// The record of a workload, with its logs and events, goes to a workload created with its id. The id is refused to an owner
// who may not read the recorded workload, whoever creates the new one.
func TestChosenWorkloadIdOfARecordedWorkload(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	for _, tt := range []struct {
		name, user, owner, recorded, workspace string
		allowed                                bool
	}{
		{"no record", ptMember, "", "", "", true},
		{"the own one", ptMember, "", ptMember, ptWorkspace, true},
		{"one of the workspace, which the user reads", ptMember, "", ptManager, ptWorkspace, true},
		{"one of another workspace", ptMember, "", ptOtherManager, ptOther, false},
		{"by an administrator", ptAdmin, "", ptOtherManager, ptOther, true},
		{"by an administrator for a member", ptAdmin, ptMember, ptManager, ptWorkspace, true},
		{"by an administrator for an isolated user", ptAdmin, isolatedUser, ptMember, ptWorkspace, false},
		{"by an administrator for its isolated owner", ptAdmin, isolatedUser, isolatedUser, ptWorkspace, true},
		{"by an administrator for a user without a record", ptAdmin, "gone", ptMember, ptWorkspace, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newIsolatedFixture(t)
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
			if tt.allowed {
				require.NoError(t, err)
				return
			}
			require.Equal(t, commonerrors.AlreadyExist, string(apierrors.ReasonForError(err)), "%v", err)
			require.True(t, apierrors.IsNotFound(f.cli.Get(t.Context(), client.ObjectKey{Name: "train"}, &v1.Workload{})))
		})
	}
}

// A workload that somebody else resumes or creates for an isolated user is one of an isolated user.
func TestWorkloadCreatedForAnIsolatedUser(t *testing.T) {
	f := newIsolatedFixture(t)
	manager := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "manager"}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}
	for owner, want := range map[string]bool{isolatedUser: true, ptMember: false, "gone": false, "": false} {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}, Spec: v1.WorkloadSpec{GroupVersionKind: v1.GroupVersionKind{Kind: common.MonarchJob}}}
		v1.SetLabel(w, v1.UserIdLabel, owner)
		err := f.h.isolateWorkload(t.Context(), manager, w)
		require.Equal(t, want, v1.IsNodeVolumesOff(w), "owner %q", owner)
		require.Equal(t, want, commonerrors.IsForbidden(err), "a kind that reads the Pods of the workspace, owner %q: %v", owner, err)
	}
	f.h.Client = interceptor.NewClient(f.h.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("not reachable")
		}})
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{v1.UserIdLabel: isolatedUser}}}
	require.Error(t, f.h.isolateWorkload(t.Context(), manager, w), "an owner that cannot be read")
}

// The events of a workload an isolated user reads are those of the workload's own object and of the Pods recorded for it: a
// name that only starts with its id can be that of another user's Pod, Service or workload. Others search by the start.
func TestIsolatedUserEvents(t *testing.T) {
	f := newIsolatedFixture(t)
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	owner := map[string]string{"train": isolatedUser, "idle": isolatedUser, "old": isolatedUser}
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Workload, error) {
		w := &dbclient.Workload{WorkloadId: id, Workspace: ptWorkspace, Cluster: "c1", GVK: `{"kind":"PyTorchJob","version":"v1"}`,
			UserId: sql.NullString{String: owner[id], Valid: true}, WorkloadUId: sql.NullString{String: "uid-" + id, Valid: true}}
		if id == "old" {
			w.Pods = sql.NullString{String: `[{"podId":"old-master-0"}]`, Valid: true}
		}
		return w, nil
	}).AnyTimes()
	db.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, id, uid string) ([]*dbclient.WorkloadPod, error) {
			require.Equal(t, "uid-"+id, uid)
			if id == "train" {
				return []*dbclient.WorkloadPod{{PodId: "train-master-0"}, {PodId: "train-worker-0"}}, nil
			}
			return nil, nil
		}).AnyTimes()
	f.h.dbClient = db
	commonconfig.SetValue("opensearch.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("opensearch.enable", "false") })
	var sent string
	t.Cleanup(commonsearch.RegisterClientForTest("c1", commonsearch.NewTestSearchClient(
		func(_, _ time.Time, _, _ string, body []byte) ([]byte, error) {
			sent = string(body)
			return []byte(emptyHits), nil
		})))
	search := func(user, id string) string {
		sent = ""
		c := f.ginContext(t, user, http.MethodPost, "{}")
		c.Set(common.Name, id)
		_, err := f.h.getWorkloadEvent(c)
		require.NoError(t, err)
		return sent
	}
	own := func(id string) string {
		return `{"bool":{"filter":[{"term":{"involvedObject.kind.keyword":"PyTorchJob"}},{"terms":{"involvedObject.name.keyword":["` + id + `"]}}]}}`
	}
	pods := func(names string) string {
		return `{"bool":{"filter":[{"term":{"involvedObject.kind.keyword":"Pod"}},{"terms":{"involvedObject.name.keyword":[` + names + `]}}]}}`
	}
	require.Contains(t, search(isolatedUser, "train"),
		`{"bool":{"minimum_should_match":1,"should":[`+own("train")+`,`+pods(`"train-master-0","train-worker-0"`)+`]}}`)
	require.Contains(t, search(isolatedUser, "old"), pods(`"old-master-0"`), "Pods of the column the table replaced")
	idle := search(isolatedUser, "idle")
	require.Contains(t, idle, own("idle"))
	require.NotContains(t, idle, `:"Pod"`, "a workload without Pods")
	require.NotContains(t, search(ptMember, "train"), "involvedObject.kind")
}

// The objects of a workload on the cluster are named and typed as the job-manager creates them.
func TestEventObjectsOfAWorkload(t *testing.T) {
	prefillDecodeRouter := []eventObject{{common.DeploymentKind, []string{"w-prefill", "w-decode", "w"}}}
	for kind, want := range map[string][]eventObject{
		common.PytorchJobKind:   {{common.PytorchJobKind, []string{"w"}}},
		common.DeploymentKind:   {{common.DeploymentKind, []string{"w"}}},
		common.RayJobKind:       {{common.RayJobKind, []string{"w"}}},
		common.AuthoringKind:    {{common.PytorchJobKind, []string{"w"}}},
		common.TorchFTKind:      {{common.DeploymentKind, []string{"w-0"}}, {common.PytorchJobKind, []string{"w-1", "w-2"}}},
		common.AtomKind:         prefillDecodeRouter,
		common.SGLangRouterKind: prefillDecodeRouter,
	} {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}, Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: kind, Version: "v1"}, Env: map[string]string{common.ReplicaCount: "2"}}}
		require.Equal(t, want, eventObjects(w), kind)
	}
}

// Somebody else who resumes a workload of an isolated user does not lend it privileged containers: its owner may open a
// shell in it.
func TestPrivilegedWorkloadIsNotResumedForAnIsolatedUser(t *testing.T) {
	f := newIsolatedFixture(t)
	manager := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: ptManager}, Spec: v1.UserSpec{Roles: []v1.UserRole{v1.DefaultRole}}}
	for name, change := range map[string]func(*v1.Workload){
		"kind with privileged containers": func(w *v1.Workload) { w.Spec.Kind = common.UnifiedJobKind },
		"privileged":                      func(w *v1.Workload) { v1.SetAnnotation(w, v1.WorkloadPrivilegedAnnotation, v1.TrueStr) },
		"Docker in Pod":                   func(w *v1.Workload) { v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, v1.TrueStr) },
		"none":                            func(*v1.Workload) {},
	} {
		for owner, isolated := range map[string]bool{isolatedUser: true, ptMember: false} {
			w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{v1.UserIdLabel: owner}},
				Spec: v1.WorkloadSpec{Workspace: ptWorkspace, GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind}}}
			change(w)
			err := f.h.isolateWorkload(t.Context(), manager, w)
			require.Equal(t, isolated && name != "none", commonerrors.IsForbidden(err), "%s, owner %s: %v", name, owner, err)
		}
	}
}

// A node is a public resource, but the workloads its answers name are only those of the isolated user. What the node has
// left is the same for everybody.
func TestIsolatedUserSeesNodesWithoutTheWorkloadsOfOthers(t *testing.T) {
	f := newIsolatedFixture(t)
	node := genMockAdminNode("c1", ptWorkspace, "")
	node.Status.Resources = genMockNodeResource(64, 1<<40, 8)
	node.Status.MachineStatus.Phase, node.Status.ClusterStatus.Phase = v1.NodeReady, v1.NodeManaged
	require.NoError(t, f.cli.Create(t.Context(), node))
	for _, owner := range []string{isolatedUser, ptMember} {
		w := genMockWorkload("c1", ptWorkspace)
		w.Name = "of-" + owner
		v1.SetLabel(w, v1.UserIdLabel, owner)
		v1.SetAnnotation(w, v1.UserNameAnnotation, owner)
		pods := []v1.WorkloadPod{{AdminNodeName: node.Name}}
		require.NoError(t, f.cli.Create(t.Context(), w))
		w.Status.Phase, w.Status.Pods = v1.WorkloadRunning, pods
		require.NoError(t, f.cli.Status().Update(t.Context(), w))
	}
	avail := map[string]view.ResourceList{}
	for user, want := range map[string][]string{isolatedUser: {"of-" + isolatedUser}, ptMember: {"of-" + isolatedUser, "of-" + ptMember}} {
		read := func(handler gin.HandlerFunc, target string) *httptest.ResponseRecorder {
			rsp := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rsp)
			c.Request = httptest.NewRequest(http.MethodGet, target, nil)
			c.Set(common.UserId, user)
			c.Set(common.Name, node.Name)
			handler(c)
			require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
			return rsp
		}
		names := func(infos []view.WorkloadInfo) (ids []string) {
			for _, w := range infos {
				ids = append(ids, w.Id)
			}
			return ids
		}
		var one view.GetNodeResponse
		require.NoError(t, json.Unmarshal(read(f.h.GetNode, "/api/v1/nodes/"+node.Name).Body.Bytes(), &one))
		require.ElementsMatch(t, want, names(one.Workloads), "the details, %s", user)
		var list view.ListNodeResponse
		require.NoError(t, json.Unmarshal(read(f.h.ListNode, "/api/v1/nodes?workspaceId="+ptWorkspace).Body.Bytes(), &list))
		require.Len(t, list.Items, 1)
		require.ElementsMatch(t, want, names(list.Items[0].Workloads), "the list, %s", user)
		avail[user] = one.AvailResources
	}
	require.Equal(t, avail[ptMember], avail[isolatedUser])
}

// A patch that meets a workload created again under the same id does not reach it: nobody authorized that one.
func TestPatchDoesNotReachAWorkloadCreatedAgain(t *testing.T) {
	f := newIsolatedFixture(t)
	w, err := f.post(t, isolatedUser, common.PytorchJobKind)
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
	err = f.patchBody(t, isolatedUser, w.Name, `{"description":"x"}`)
	require.True(t, commonerrors.IsNotFound(err), "%v", err)
	got := &v1.Workload{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: w.Name}, got))
	require.NotEqual(t, "x", v1.GetDescription(got))
}

// The message of a waiting workload names an earlier one of the workspace. An isolated user is told how many there are
// and not which, also of a workload from before the isolation; another member is told both.
func TestQueueMessageNamesNoWorkloadToAnIsolatedUser(t *testing.T) {
	f := newIsolatedFixture(t)
	const message = "In queue - insufficient resources. Blocked by earlier 2 workloads, like of-another-user-x7k2p"
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "waiting", Labels: map[string]string{v1.UserIdLabel: isolatedUser}},
		Spec: v1.WorkloadSpec{Workspace: ptWorkspace, GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"}}}
	require.NoError(t, f.cli.Create(t.Context(), w))
	w.Status.Phase, w.Status.Message, w.Status.QueuePosition = v1.WorkloadPending, message, 1
	require.NoError(t, f.cli.Status().Update(t.Context(), w))
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	conditions, err := json.Marshal([]metav1.Condition{{Type: string(v1.AdminScheduling), Status: metav1.ConditionTrue, Message: message}})
	require.NoError(t, err)
	row := &dbclient.Workload{WorkloadId: "waiting", Workspace: ptWorkspace, GVK: `{"kind":"PyTorchJob","version":"v1"}`,
		UserId: sql.NullString{String: isolatedUser, Valid: true}, Phase: sql.NullString{String: string(v1.WorkloadPending), Valid: true},
		Conditions: sql.NullString{String: string(conditions), Valid: true}}
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), "waiting").Return(row, nil).AnyTimes()
	db.EXPECT().ListWorkloadPods(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	db.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	db.EXPECT().SelectWorkloadsForList(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]*dbclient.Workload{row}, nil).AnyTimes()
	db.EXPECT().CountWorkloads(gomock.Any(), gomock.Any()).Return(1, nil).AnyTimes()
	db.EXPECT().GetWorkloadStatisticsByWorkloadIDs(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	f.h.dbClient = db
	for user, named := range map[string]bool{isolatedUser: false, ptMember: true} {
		for name, handler := range map[string]func(*gin.Context) (interface{}, error){
			"details": f.h.getWorkload, "list": f.h.listWorkload, "pending reason": f.h.getWorkloadPendingReason} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/workloads?workspaceId="+ptWorkspace, nil)
			c.Set(common.UserId, user)
			c.Set(common.Name, "waiting")
			res, err := handler(c)
			require.NoError(t, err, name)
			answer, err := json.Marshal(res)
			require.NoError(t, err)
			require.Contains(t, string(answer), "Blocked by earlier 2 workloads", "%s, %s", user, name)
			require.Equal(t, named, strings.Contains(string(answer), "of-another-user"), "%s, %s: %s", user, name, answer)
		}
	}
}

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
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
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

	_, err := f.post(t, isolatedUser, common.PytorchJobKind)
	require.NoError(t, err)
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		_, err = f.post(t, isolatedUser, kind)
		require.True(t, commonerrors.IsForbidden(err), "%s runs privileged containers: %v", kind, err)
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

// An isolated user chooses an id that no workload on record has, whoever it belongs to and whether it was deleted, and
// none without the records. One who may not create the workload is not told that the id is taken.
func TestIsolatedUserChoosesANewWorkloadId(t *testing.T) {
	for _, tt := range []struct {
		name, user, workspace, db string
		records                   int
		refused                   func(error) bool
	}{
		{"a new id", isolatedUser, ptWorkspace, "true", 0, nil},
		{"an id on record", isolatedUser, ptWorkspace, "true", 1, commonerrors.IsAlreadyExist},
		{"an id on record, in another workspace", isolatedUser, ptOther, "true", 1, commonerrors.IsForbidden},
		{"no records", isolatedUser, ptWorkspace, "false", 0, commonerrors.IsForbidden},
		{"a member with the default role", ptMember, ptWorkspace, "true", 1, nil},
		{"a member with the default role, no records", ptMember, ptWorkspace, "false", 0, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commonconfig.SetValue("db.enable", tt.db)
			t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
			f := newIsolatedFixture(t)
			db := mockdb.NewMockInterface(gomock.NewController(t))
			// GetWorkload leaves out the deleted workloads, and the count has them.
			db.EXPECT().GetWorkload(gomock.Any(), "train").Return(nil, commonerrors.NewNotFound(v1.WorkloadKind, "train")).AnyTimes()
			db.EXPECT().CountWorkloads(gomock.Any(), sqrl.Eq{"workload_id": "train"}).Return(tt.records, nil).AnyTimes()
			f.h.dbClient = db
			body, err := json.Marshal(map[string]any{
				"displayName": "pt", "workloadId": "train", "workspaceId": tt.workspace, "images": []string{"img"}, "entryPoints": []string{"sleep"},
				"groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
				"resources":        []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
			})
			require.NoError(t, err)
			_, err = f.h.createWorkload(f.ginContext(t, tt.user, http.MethodPost, string(body)))
			created := f.cli.Get(t.Context(), client.ObjectKey{Name: "train"}, &v1.Workload{})
			if tt.refused == nil {
				require.NoError(t, err)
				require.NoError(t, created)
				return
			}
			require.True(t, tt.refused(err), "%v", err)
			require.Error(t, created)
		})
	}
}

// The events of a workload are found by the start of its id. An isolated user gets those of the workload's own object and
// Pods only, and none of another workload whose id starts with the same text; a member with the default role gets them all.
// A workload that is not dispatched has no object yet, so one with its name belongs to another workload.
func TestIsolatedUserReadsEventsOfTheOwnObjects(t *testing.T) {
	const (
		object = `{"bool":{"filter":[{"terms":{"involvedObject.kind.keyword":["PyTorchJob"]}},{"terms":{"involvedObject.name.keyword":["train"]}}]}}`
		pods   = `{"bool":{"filter":[{"terms":{"involvedObject.kind.keyword":["Pod"]}},{"terms":{"involvedObject.name.keyword":["train-master-0","train-worker-0"]}}]}}`
		noPods = `{"bool":{"filter":[{"terms":{"involvedObject.kind.keyword":["Pod"]}},{"terms":{"involvedObject.name.keyword":[]}}]}}`
	)
	var body []byte
	withOpenSearch(t, "c1", emptyHits)
	t.Cleanup(commonsearch.RegisterClientForTest("c1", commonsearch.NewTestSearchClient(
		func(_, _ time.Time, _, _ string, b []byte) ([]byte, error) { body = b; return []byte(emptyHits), nil })))
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	rows := []*dbclient.WorkloadPod{{PodId: "train-master-0"}, {PodId: "train-worker-0"}}
	dispatched := []metav1.Condition{{Type: string(v1.AdminDispatched), Reason: commonworkload.GenerateDispatchReason(1),
		LastTransitionTime: metav1.Now()}}
	for _, tt := range []struct {
		name, user, column string
		rows               []*dbclient.WorkloadPod
		conditions         []metav1.Condition
		want               string
	}{
		{"dispatched", isolatedUser, "", rows, dispatched, object + "," + pods},
		{"the Pods in the record of the workload", isolatedUser, `[{"podId":"train-master-0"},{"podId":"train-worker-0"}]`, nil, dispatched, object + "," + pods},
		{"not dispatched", isolatedUser, "", nil, nil, noPods},
		{"a member with the default role", ptMember, "", rows, dispatched, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			commonconfig.SetValue("db.enable", "true")
			f := newIsolatedFixture(t)
			require.NoError(t, f.cli.Create(t.Context(), &v1.ResourceTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "authoring", Labels: map[string]string{v1.WorkloadVersionLabel: "v1"},
					Annotations: map[string]string{v1.WorkloadKindLabel: common.AuthoringKind}},
				Spec: v1.ResourceTemplateSpec{GroupVersionKind: v1.GroupVersionKind{Version: "v1", Kind: common.PytorchJobKind}}}))
			conditions, err := json.Marshal(tt.conditions)
			require.NoError(t, err)
			db := mockdb.NewMockInterface(gomock.NewController(t))
			db.EXPECT().GetWorkload(gomock.Any(), "train").Return(&dbclient.Workload{WorkloadId: "train", Workspace: ptWorkspace, Cluster: "c1",
				GVK: `{"version":"v1","kind":"Authoring"}`, UserId: sql.NullString{String: tt.user, Valid: true},
				WorkloadUId: sql.NullString{String: "uid-1", Valid: true}, Pods: sql.NullString{String: tt.column, Valid: tt.column != ""},
				Conditions: sql.NullString{String: string(conditions), Valid: true}}, nil).AnyTimes()
			db.EXPECT().ListWorkloadPods(gomock.Any(), "train", "uid-1").Return(tt.rows, nil).AnyTimes()
			f.h.dbClient = db
			c := f.ginContext(t, tt.user, http.MethodPost, `{}`)
			c.Set(common.Name, "train")
			_, err = f.h.getWorkloadEvent(c)
			require.NoError(t, err)
			if tt.want == "" {
				require.NotContains(t, string(body), "should")
			} else {
				require.Contains(t, string(body), `{"bool":{"minimum_should_match":1,"should":[`+tt.want+`]}}`)
			}
		})
	}

	// Without the database the Pods are in the status of the workload.
	commonconfig.SetValue("db.enable", "false")
	f := newIsolatedFixture(t)
	w := newWorkloadForLog("train", "c1", ptWorkspace)
	w.Status.Pods = []v1.WorkloadPod{{PodId: "train-master-0"}, {PodId: "train-worker-0"}}
	query := &view.ListLogRequest{}
	require.NoError(t, f.h.limitEvents(f.ginContext(t, isolatedUser, http.MethodPost, `{}`), w, query))
	require.Contains(t, string(buildSearchBody(query, w.Name)), `"should":[`+pods+`]`)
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

// The workload of a user whom the identity of the request isolates is marked before the record has the role, by the create
// route and by the check of the handlers that create workloads themselves.
func TestWorkloadOfAUserIsolatedByTheRequest(t *testing.T) {
	f := newIsolatedFixture(t)
	body, err := json.Marshal(map[string]any{"displayName": "pt", "workspaceId": ptWorkspace, "images": []string{"img"},
		"entryPoints": []string{"sleep"}, "groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
		"resources": []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}}})
	require.NoError(t, err)
	for _, isolated := range []bool{true, false} {
		c := f.ginContext(t, ptMember, http.MethodPost, string(body))
		if isolated {
			c.Request = c.Request.WithContext(extauth.WithOverlay(c.Request.Context(),
				&extauth.Overlay{UserId: ptMember, Roles: []v1.UserRole{v1.IsolatedUserRole}}))
		}
		res, err := f.h.createWorkload(c)
		require.NoError(t, err)
		w := &v1.Workload{}
		require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: res.(*view.CreateWorkloadResponse).WorkloadId}, w))
		require.Equal(t, isolated, v1.IsNodeVolumesOff(w))
		own := &v1.Workload{Spec: v1.WorkloadSpec{Workspace: ptWorkspace}}
		require.NoError(t, f.h.accessController.AuthorizeWorkloadCreate(c.Request.Context(), ptMember, own))
		require.Equal(t, isolated, v1.IsNodeVolumesOff(own))
	}
}

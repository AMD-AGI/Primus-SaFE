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
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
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
	for _, verb := range []v1.RoleVerb{v1.GetVerb, v1.ListVerb} {
		require.False(t, f.allowed(t, isolatedUser, "", v1.NodeKind, verb), "a node names the workloads on it, %s", verb)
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

// The events of a workload are refused to an isolated user when another user's workload has an id that starts with its id.
func TestIsolatedUserEvents(t *testing.T) {
	f := newIsolatedFixture(t)
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train"}, Spec: v1.WorkloadSpec{Workspace: ptWorkspace}}
	check := func(user string) error {
		c := f.ginContext(t, user, http.MethodPost, "")
		return f.h.checkEventsOfWorkload(c, w)
	}
	require.True(t, commonerrors.IsForbidden(check(isolatedUser)), "without the database")
	require.NoError(t, check(ptMember))

	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	others := 0
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().CountWorkloads(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, q sqrl.Sqlizer) (int, error) {
		cond, args, err := q.ToSql()
		require.NoError(t, err)
		require.Contains(t, cond, "LIKE")
		require.ElementsMatch(t, []any{ptWorkspace, "train%", isolatedUser}, args)
		return others, nil
	}).Times(2)
	f.h.dbClient = db
	require.NoError(t, check(isolatedUser))
	others = 1
	require.True(t, commonerrors.IsForbidden(check(isolatedUser)))
	require.NoError(t, check(ptMember))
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

/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// importantFixture returns a handler with workspaces ws-a and ws-b, a manager of ws-a, a system
// administrator, a member of both workspaces and an outsider of ws-a.
func importantFixture(t *testing.T) *Handler {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := redactUser("manager", v1.DefaultRole)
	commonuser.AssignWorkspace(manager, "ws-a")
	commonuser.AssignManagedWorkspace(manager, "ws-a")
	admin := redactUser("admin", v1.SystemAdminRole)
	member := redactUser("member", v1.DefaultRole)
	commonuser.AssignWorkspace(member, "ws-a", "ws-b")
	outsider := redactUser("outsider", v1.DefaultRole)
	commonuser.AssignWorkspace(outsider, "ws-b")
	objs := []client.Object{manager, admin, member, outsider}
	for _, name := range []string{"ws-a", "ws-b"} {
		objs = append(objs, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	return newChartTeamsHandler(t, interceptor.Funcs{}, objs...)
}

// callImportant runs the set or unset handler as the user on the workspace and member.
func callImportant(h *Handler, important bool, userId, workspace, member string) int {
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	method, fn := http.MethodPut, h.SetWorkspaceImportantUser
	if !important {
		method, fn = http.MethodDelete, h.UnsetWorkspaceImportantUser
	}
	c.Request = httptest.NewRequest(method, "/", nil)
	c.Set(common.UserId, userId)
	c.Set(common.Name, workspace)
	c.Params = gin.Params{{Key: memberParam, Value: member}}
	fn(c)
	return rsp.Code
}

// storedUser reads the user record.
func storedUser(t *testing.T, h *Handler, name string) *v1.User {
	t.Helper()
	user := &v1.User{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: name}, user))
	return user
}

// A manager marks members of the managed workspace only; a system administrator marks any member.
func TestSetWorkspaceImportantUserPermissions(t *testing.T) {
	h := importantFixture(t)
	require.Equal(t, http.StatusOK, callImportant(h, true, "manager", "ws-a", "member"))
	require.True(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "member"), "ws-a"))

	require.Equal(t, http.StatusForbidden, callImportant(h, true, "manager", "ws-b", "member"))
	require.Equal(t, http.StatusForbidden, callImportant(h, true, "member", "ws-b", "member"))
	require.False(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "member"), "ws-b"))

	require.Equal(t, http.StatusOK, callImportant(h, true, "admin", "ws-b", "member"))
	require.True(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "member"), "ws-b"))

	require.Equal(t, http.StatusOK, callImportant(h, false, "manager", "ws-a", "member"))
	require.False(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "member"), "ws-a"))
	require.True(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "member"), "ws-b"))
}

// Only a member of the workspace can be marked as an important user of it.
func TestSetWorkspaceImportantUserRequiresMember(t *testing.T) {
	h := importantFixture(t)
	require.Equal(t, http.StatusBadRequest, callImportant(h, true, "admin", "ws-a", "outsider"))
	require.False(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "outsider"), "ws-a"))
}

// An important user may use high priority in the workspaces where the user is important only.
func TestImportantUserHighPriorityPerWorkspace(t *testing.T) {
	h := importantFixture(t)
	require.Equal(t, http.StatusOK, callImportant(h, true, "manager", "ws-a", "member"))
	member := storedUser(t, h, "member")
	outsider := storedUser(t, h, "outsider")
	commonuser.AddImportantWorkspace(outsider, "ws-a")

	authorize := func(user *v1.User, workspace, kind string, verb v1.RoleVerb) error {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		c.Set(common.UserId, user.Name)
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{v1.UserIdLabel: user.Name}},
			Spec:       v1.WorkloadSpec{Workspace: workspace},
		}
		roles := h.accessController.GetRoles(context.Background(), user)
		return h.authWorkloadAction(c, workload, verb, kind, user, roles)
	}
	require.NoError(t, authorize(member, "ws-a", generatePriority(common.HighPriorityInt), v1.CreateVerb))
	require.NoError(t, authorize(member, "ws-a", generatePriority(common.HighPriorityInt), v1.UpdateVerb))
	require.Error(t, authorize(member, "ws-b", generatePriority(common.HighPriorityInt), v1.CreateVerb))
	require.NoError(t, authorize(member, "ws-b", generatePriority(common.MedPriorityInt), v1.CreateVerb))
	require.Error(t, authorize(outsider, "ws-a", generatePriority(common.HighPriorityInt), v1.CreateVerb))
}

// In external mode without recorded groups and teams, membership through them is unknown, so a
// user the record does not name may be marked.
func TestSetWorkspaceImportantUserUnknownMembership(t *testing.T) {
	useRecordedIdentity(t, commonconfig.AuthModeExternal, false)
	h := importantFixture(t)
	require.Equal(t, http.StatusOK, callImportant(h, true, "admin", "ws-a", "outsider"))
	require.True(t, commonuser.IsWorkspaceImportant(storedUser(t, h, "outsider"), "ws-a"))
}

// The important user role in a user's roles grants nothing outside the workspace-scoped check.
func TestImportantUserRoleInRolesIsIgnored(t *testing.T) {
	h := importantFixture(t)
	member := storedUser(t, h, "member")
	member.Spec.Roles = append(member.Spec.Roles, v1.ImportantUserRole)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	c.Set(common.UserId, member.Name)
	workload := &v1.Workload{Spec: v1.WorkloadSpec{Workspace: "ws-b"}}
	roles := h.accessController.GetRoles(context.Background(), member)
	require.Error(t, h.authWorkloadAction(c, workload, v1.CreateVerb,
		generatePriority(common.HighPriorityInt), member, roles))
}

// The user response lists the accessible workspaces where the user is an important user.
func TestUserResponseItemImportantWorkspaces(t *testing.T) {
	h := importantFixture(t)
	member := storedUser(t, h, "member")
	commonuser.AssignImportantWorkspace(member, "ws-a", "ws-gone")
	item := h.cvtToUserResponseItem(context.Background(), member)
	require.Equal(t, []string{"ws-a"}, item.ImportantWorkspaces)
}

// The members view lists every user marked as an important user of the workspace, and those of
// them who are no longer members.
func TestListWorkspaceMembersImportantUsers(t *testing.T) {
	h := importantFixture(t)
	require.Equal(t, http.StatusOK, callImportant(h, true, "admin", "ws-a", "member"))
	teamUser := redactUser("team-user", v1.DefaultRole)
	commonuser.DelWorkspace(teamUser)
	commonuser.AddImportantWorkspace(teamUser, "ws-a")
	require.NoError(t, h.Create(context.Background(), teamUser))

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, "admin")
	c.Set(common.Name, "ws-a")
	h.ListWorkspaceMembers(c)
	require.Equal(t, http.StatusOK, rsp.Code)
	var got view.WorkspaceMembersResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	require.Equal(t, []string{"member", "team-user"}, got.ImportantUsers)
	require.Len(t, got.ImportantNonMembers, 1)
	require.Equal(t, "team-user", got.ImportantNonMembers[0].Id)
}

// A team member is registered when SaFE has a user record for it.
func TestIsUserRegistered(t *testing.T) {
	h := importantFixture(t)
	require.True(t, h.isUserRegistered(context.Background(), "member"))
	require.False(t, h.isUserRegistered(context.Background(), "never-signed-in"))
	require.False(t, h.isUserRegistered(context.Background(), ""))
}

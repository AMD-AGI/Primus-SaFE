/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

func memberTier(name, tier string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PolicySpec{Rules: rules, Tier: &v1.PolicyTier{Name: tier}}}
	v1.SetLabel(p, v1.PolicyTypeLabel, v1.PolicyTypeTier)
	return p
}

func memberPrivilege(name string, grantable bool, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PolicySpec{Rules: rules, Privilege: &v1.PolicyPrivilege{Name: name}}}
	if grantable {
		v1.SetLabel(p, v1.PolicyPrivilegeGrantableLabel, v1.PolicyGrantableWorkspaceAdmin)
	}
	return p
}

// memberPolicyFixture returns a handler with workspace ws-a, whose config binds the Basic tier by
// default, and ws-b without a config; a manager of ws-a, a system administrator, a member of both
// and an outsider of ws-a; the tiers Basic and Advanced and two privileges.
func memberPolicyFixture(t *testing.T) *Handler {
	t.Helper()
	return memberPolicyFixtureWith(t, interceptor.Funcs{})
}

// memberPolicyFixtureWith is memberPolicyFixture with the client calls passing through funcs.
func memberPolicyFixtureWith(t *testing.T, funcs interceptor.Funcs) *Handler {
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
	objs := []client.Object{manager, admin, member, outsider,
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}},
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-b"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}},
		memberTier("basic", "Basic", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}}),
		memberTier("adv", "Advanced", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"},
			MaxRuntime: map[string]int{"Train": 7200, "CICD": 43200}}),
		memberPrivilege("no-idle", true, v1.PolicyRules{IdleTime: v1.NoLimitStr}),
		memberPrivilege("long-run", false, v1.PolicyRules{MaxRuntime: map[string]int{"Train": v1.NoLimit}}),
		&v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws-a"},
			Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws-a"},
				AllOf: &v1.PolicyBindings{Default: []string{"basic"}}}},
		&v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
			Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
				AllOf: &v1.PolicyBindings{Default: []string{"basic"}}}},
	}
	return newChartTeamsHandler(t, funcs, objs...)
}

func callMemberPolicy(h *Handler, userId, workspace, member string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, userId)
	c.Set(common.Name, workspace)
	c.Params = gin.Params{{Key: memberParam, Value: member}}
	h.PutMemberPolicy(c)
	return rsp
}

func listMemberPolicies(h *Handler, userId, workspace, users string) *httptest.ResponseRecorder {
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/?users="+users, nil)
	c.Set(common.UserId, userId)
	c.Set(common.Name, workspace)
	h.ListMemberPolicies(c)
	return rsp
}

// storedConfig reads a config and checks that the policy webhook would admit it.
func storedConfig(t *testing.T, h *Handler, name string) *v1.PolicyConfig {
	t.Helper()
	cfg := &v1.PolicyConfig{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: name}, cfg))
	list := &v1.PolicyList{}
	require.NoError(t, h.List(t.Context(), list))
	lookup := func(name string) *v1.Policy {
		for i := range list.Items {
			if list.Items[i].Name == name {
				return &list.Items[i]
			}
		}
		return nil
	}
	assert.Empty(t, commonpolicy.ValidateConfig(cfg, lookup, commonpolicy.ValidateOptions{PhaseB: true}))
	return cfg
}

func TestPutMemberPolicyTierPersonalAndPrivileges(t *testing.T) {
	h := memberPolicyFixture(t)
	rsp := callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier:       strPtr("Advanced"),
		Personal:   &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "4"}, MaxRuntime: map[string]int{"Train": 3600}},
		Privileges: &[]string{"no-idle"},
	}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.MemberPolicy{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "Advanced", got.Tier)
	assert.Equal(t, "Basic", got.InheritedTier)
	assert.Equal(t, []string{"no-idle"}, got.Privileges)
	assert.Equal(t, view.EffectiveResources{GPU: "4", GPUPolicy: "ws-a-member", CPU: "100", CPUPolicy: "basic"}, got.MaxResources)
	assert.Equal(t, map[string]int{"Train": 3600}, got.Personal.MaxRuntime)

	cfg := storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, []string{"adv", "ws-a-member", "no-idle"}, cfg.Spec.OneOf.Users["member"])
	personal, err := h.getPolicyObject(t.Context(), "ws-a-member")
	require.NoError(t, err)
	assert.Equal(t, &v1.PolicyTier{Name: "Advanced", Personal: true}, personal.Spec.Tier)
	assert.Equal(t, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "4"}, MaxRuntime: map[string]int{"Train": 3600}},
		personal.Spec.Rules)
	assert.Empty(t, personal.Spec.WorkloadKinds)
	assert.Equal(t, "member", v1.GetLabel(personal, v1.PolicyUserLabel))

	// Back to the default tier: the personal policies follow it to Basic.
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, []string{"ws-a-member", "no-idle"}, cfg.Spec.OneOf.Users["member"])
	personal, err = h.getPolicyObject(t.Context(), "ws-a-member")
	require.NoError(t, err)
	assert.Equal(t, "Basic", personal.Spec.Tier.Name)

	// Dropping a personal value drops it from the policy; dropping all of them removes the member's entry.
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "4"}}}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	personal, err = h.getPolicyObject(t.Context(), "ws-a-member")
	require.NoError(t, err)
	assert.Empty(t, personal.Spec.Rules.MaxRuntime)
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Personal: &view.MemberPersonal{}, Privileges: &[]string{}}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Nil(t, cfg.Spec.OneOf)
	_, err = h.getPolicyObject(t.Context(), "ws-a-member")
	assert.Error(t, err)
}

func TestPutMemberPolicyPermissions(t *testing.T) {
	h := memberPolicyFixture(t)
	change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("Advanced")}}
	assert.Equal(t, http.StatusForbidden, callMemberPolicy(h, "manager", "ws-a", "manager", change).Code, "not themselves")
	assert.Equal(t, http.StatusForbidden, callMemberPolicy(h, "manager", "ws-b", "member", change).Code, "only managed workspaces")
	assert.Equal(t, http.StatusForbidden, callMemberPolicy(h, "member", "ws-a", "member", change).Code)
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "outsider", change).Code, "members only")
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("Missing")}}).Code)

	// A manager grants and revokes only the privileges that admit it; the others stay.
	grant := func(user string, names ...string) int {
		return callMemberPolicy(h, user, "ws-a", "member", view.PutMemberPolicyRequest{
			MemberPolicyChange: view.MemberPolicyChange{Privileges: &names}}).Code
	}
	assert.Equal(t, http.StatusForbidden, grant("manager", "long-run"))
	assert.Equal(t, http.StatusOK, grant("admin", "long-run"))
	assert.Equal(t, http.StatusOK, grant("manager", "no-idle"))
	assert.Equal(t, []string{"no-idle", "long-run"}, storedConfig(t, h, "workspace-ws-a").Spec.OneOf.Users["member"])

	// A config changed since it was read is a conflict.
	stale := change
	stale.ResourceVersion = "1"
	assert.Equal(t, http.StatusConflict, callMemberPolicy(h, "admin", "ws-a", "member", stale).Code)
}

func TestPutMemberPolicyCreatesInheritingConfig(t *testing.T) {
	h := memberPolicyFixture(t)
	rsp := callMemberPolicy(h, "admin", "ws-b", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "2", Memory: "64"}}}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg := storedConfig(t, h, "workspace-ws-b")
	assert.Equal(t, []string{"basic"}, cfg.Spec.AllOf.Default, "keeps what the cluster config binds")
	assert.Equal(t, []string{"ws-b-member"}, cfg.Spec.OneOf.Users["member"])
	personal, err := h.getPolicyObject(t.Context(), "ws-b-member")
	require.NoError(t, err)
	assert.Equal(t, "Basic", personal.Spec.Tier.Name)
	assert.Equal(t, "64Gi", personal.Spec.Rules.MaxResources.Memory)
}

func TestListMemberPolicies(t *testing.T) {
	h := memberPolicyFixture(t)
	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("Advanced")}}).Code)

	rsp := listMemberPolicies(h, "manager", "ws-a", "outsider,admin,member")
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.ListMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "workspace-ws-a", got.Config)
	assert.NotEmpty(t, got.ResourceVersion)
	assert.Equal(t, "Basic", got.DefaultTier)
	assert.Equal(t, []view.WorkspaceTeamPolicy{}, got.Teams)
	assert.False(t, got.QuotaFromPolicies)
	require.Len(t, got.Items, 1, "the users query names members only")
	assert.Equal(t, "member", got.Items[0].User)
	assert.Equal(t, "Advanced", got.Items[0].Tier)
	assert.Equal(t, "16", got.Items[0].MaxResources.GPU)

	rsp = listMemberPolicies(h, "manager", "ws-a", "manager")
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got = view.ListMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	require.Len(t, got.Items, 2)
	assert.Equal(t, "manager", got.Items[0].User)
	assert.Empty(t, got.Items[0].Tier)
	assert.Equal(t, "8", got.Items[0].MaxResources.GPU)

	assert.Equal(t, http.StatusForbidden, listMemberPolicies(h, "member", "ws-a", "").Code)
	assert.Equal(t, http.StatusForbidden, listMemberPolicies(h, "manager", "ws-b", "").Code)
}

func TestBatchMemberPolicies(t *testing.T) {
	h := memberPolicyFixture(t)
	raw, _ := json.Marshal(view.BatchMemberPolicyRequest{Users: []string{"member", "manager", "outsider"},
		Change: view.MemberPolicyChange{Tier: strPtr("Advanced")}})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, "manager")
	c.Set(common.Name, "ws-a")
	h.BatchMemberPolicies(c)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.BatchMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	require.Len(t, got.Results, 3)
	assert.Empty(t, got.Results[0].Error)
	assert.Contains(t, got.Results[1].Error, "may not change their own")
	assert.Contains(t, got.Results[2].Error, "not a member")
	assert.Equal(t, []string{"adv"}, storedConfig(t, h, "workspace-ws-a").Spec.OneOf.Users["member"])

	raw, _ = json.Marshal(view.BatchMemberPolicyRequest{Users: []string{"member"},
		Change: view.MemberPolicyChange{Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "4"}}}})
	rsp = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, "manager")
	c.Set(common.Name, "ws-a")
	h.BatchMemberPolicies(c)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, "personal values are not set in a batch: "+rsp.Body.String())
}

// A workspace without a config that still sets legacy low utilization or idle time is not given one
// here, which would stop reading them.
func TestMemberPolicyWritesWaitForPhaseA(t *testing.T) {
	h := memberPolicyFixture(t)
	ws := &v1.Workspace{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "ws-b"}, ws))
	ws.Spec.IdleTime = map[v1.WorkspaceScope]string{v1.SandboxScope: "2h"}
	require.NoError(t, h.Update(t.Context(), ws))
	change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("Advanced")}}
	rsp := callMemberPolicy(h, "admin", "ws-b", "member", change)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	rsp = callWorkspaceTiers(h, "admin", "ws-b", view.PutWorkspaceTiersRequest{Default: strPtr("Advanced")})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(h.Get(t.Context(), client.ObjectKey{Name: "workspace-ws-b"}, &v1.PolicyConfig{})))
}

// A tier of another cluster is not offered, and a tier name held by two policies is refused.
func TestMemberPolicyTierLookup(t *testing.T) {
	h := memberPolicyFixture(t)
	other := memberTier("c2-gpu64", "c2-gpu64", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "64"}})
	v1.SetLabel(other, v1.PolicyTierClusterLabel, "c2")
	require.NoError(t, h.Create(t.Context(), other))
	change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("c2-gpu64")}}
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "member", change).Code)
	rsp := callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("c2-gpu64")})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())

	require.NoError(t, h.Create(t.Context(), memberTier("adv-2", "Advanced", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "24"}})))
	change.Tier = strPtr("Advanced")
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", change)
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Contains(t, rsp.Body.String(), "tier Advanced is held by several policies (adv, adv-2)")
}

// Personal policies are checked before anything is written; a change of personal values alone moves
// the config's resourceVersion; a failed binding write undoes the personal policies written.
func TestPutMemberPolicyWritesSafely(t *testing.T) {
	failBindings := false
	h := memberPolicyFixtureWith(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if cfg, ok := obj.(*v1.PolicyConfig); ok && failBindings && cfg.Spec.OneOf != nil && cfg.Spec.OneOf.Users["other"] != nil {
				return apierrors.NewInternalError(errors.New("injected"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	taken := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "ws-a-member-idle-sandbox"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: "1h"}}}
	require.NoError(t, h.Create(t.Context(), taken))
	personal := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "4"}, MaxRuntime: map[string]int{"Train": 3600},
			IdleTime: map[string]string{"Sandbox": "2h"}}}}
	assert.Equal(t, http.StatusConflict, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	_, err := h.getPolicyObject(t.Context(), "ws-a-member")
	assert.Error(t, err, "nothing is written before every personal policy is checked")
	require.NoError(t, h.Delete(t.Context(), taken))

	tooShort := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Personal: &view.MemberPersonal{MaxRuntime: map[string]int{"Train": 1}}}}
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "member", tooShort).Code)

	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	version := storedConfig(t, h, "workspace-ws-a").ResourceVersion
	personal.Personal.MaxResources.GPU = "6"
	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	assert.NotEqual(t, version, storedConfig(t, h, "workspace-ws-a").ResourceVersion)

	failBindings = true
	other := redactUser("other", v1.DefaultRole)
	commonuser.AssignWorkspace(other, "ws-a")
	require.NoError(t, h.Create(t.Context(), other))
	rsp := callMemberPolicy(h, "admin", "ws-a", "other", personal)
	assert.Equal(t, http.StatusInternalServerError, rsp.Code, rsp.Body.String())
	_, err = h.getPolicyObject(t.Context(), "ws-a-other")
	assert.Error(t, err, "the personal policy written is undone")
	_, err = h.getPolicyObject(t.Context(), "ws-a-other-idle-sandbox")
	assert.Error(t, err, "the personal policy written is undone")
}

func callWorkspaceTiers(h *Handler, userId, workspace string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, userId)
	c.Set(common.Name, workspace)
	h.PutWorkspaceTiers(c)
	return rsp
}

func TestPutWorkspaceTiers(t *testing.T) {
	h := memberPolicyFixture(t)
	total := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "team-total"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "64"}}}}
	require.NoError(t, h.Create(t.Context(), total))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Teams = map[string][]string{"t1": {"team-total"}}
	require.NoError(t, h.Update(t.Context(), cfg))

	rsp := callWorkspaceTiers(h, "manager", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("Advanced")})
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{
		Default: strPtr("Advanced"), Teams: map[string]string{"t1": "Basic", "t2": "Advanced"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.ListMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "Advanced", got.DefaultTier)
	assert.Equal(t, "c1", got.Cluster)
	assert.Equal(t, []view.WorkspaceTeamPolicy{
		{Team: "t1", Tier: "Basic", Total: &v1.ResourceCap{GPU: "64"}},
		{Team: "t2", Tier: "Advanced"},
	}, got.Teams)
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, []string{"adv"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, []string{"basic", "team-total"}, cfg.Spec.AllOf.Teams["t1"])

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Teams: map[string]string{"t1": "", "t2": ""}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, map[string][]string{"t1": {"team-total"}}, cfg.Spec.AllOf.Teams)

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("Missing")})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("Basic"), ResourceVersion: "1"})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())

	rsp = callWorkspaceTiers(h, "admin", "ws-b", view.PutWorkspaceTiersRequest{Teams: map[string]string{"t1": "Advanced"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-b")
	assert.Equal(t, []string{"basic"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, []string{"adv"}, cfg.Spec.AllOf.Teams["t1"])
}

// A workspace manager's personal values stay within the workspace's hard limits and count against
// the team totals; a system administrator's do neither, and a tier change keeps how they count.
func TestPutMemberPolicyManagerLimits(t *testing.T) {
	h := memberPolicyFixture(t)
	hard := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "hard"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{"Train": 7200}}}}
	require.NoError(t, h.Create(t.Context(), hard))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Default = append(cfg.Spec.AllOf.Default, "hard")
	require.NoError(t, h.Update(t.Context(), cfg))
	set := func(user string, personal view.MemberPersonal) *httptest.ResponseRecorder {
		return callMemberPolicy(h, user, "ws-a", "member", view.PutMemberPolicyRequest{
			MemberPolicyChange: view.MemberPolicyChange{Personal: &personal}})
	}
	counted := func() bool {
		p, err := h.getPolicyObject(t.Context(), "ws-a-member")
		require.NoError(t, err)
		return v1.GetAnnotation(p, v1.PolicyTeamCountedAnnotation) == v1.TrueStr
	}

	for _, over := range []view.MemberPersonal{
		{MaxResources: &v1.ResourceCap{GPU: "32"}},
		{MaxResources: &v1.ResourceCap{GPU: v1.NoLimitStr}},
		{MaxRuntime: map[string]int{"Train": 86400}},
		{MaxRuntime: map[string]int{"Train": v1.NoLimit}},
	} {
		rsp := set("manager", over)
		assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
		assert.Contains(t, rsp.Body.String(), "above the workspace limit")
	}
	rsp := set("manager", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "8"}, MaxRuntime: map[string]int{"Train": 3600}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, counted())

	rsp = set("admin", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.False(t, counted())
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("Advanced")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.False(t, counted(), "a tier change keeps how the values count")
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr(""),
			Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}}}})
	require.Equal(t, http.StatusOK, rsp.Code, "the values sent again unchanged are not checked: "+rsp.Body.String())
	assert.False(t, counted(), "the values sent again unchanged keep how they count")

	// The hard limits of the member's teams apply too.
	commonconfig.SetValue("auth.mode", string(commonconfig.AuthModeExternal))
	commonconfig.SetValue("auth.scim.enabled", "true")
	t.Cleanup(func() {
		commonconfig.UnsetValue("auth.mode")
		commonconfig.UnsetValue("auth.scim.enabled")
	})
	member := &v1.User{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "member"}, member))
	v1.SetAnnotation(member, v1.ScimTeamsAnnotation, `["t1"]`)
	require.NoError(t, h.Update(t.Context(), member))
	teamHard := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "team-hard"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "4"}}}}
	require.NoError(t, h.Create(t.Context(), teamHard))
	cfg = storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Teams = map[string][]string{"t1": {"team-hard"}}
	require.NoError(t, h.Update(t.Context(), cfg))
	rsp = set("manager", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "8"}})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "Policy team-hard")
}

// Restoring a member's bindings works on the config as stored now and keeps what others changed.
func TestRestoreMemberBindings(t *testing.T) {
	h := memberPolicyFixture(t)
	ws := &v1.Workspace{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Name: "ws-a"}, ws))
	s, err := h.loadMemberPolicyState(t.Context(), ws)
	require.NoError(t, err)
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.OneOf = &v1.PolicyBindings{Users: map[string][]string{"outsider": {"no-idle"}}}
	require.NoError(t, h.Update(t.Context(), cfg))

	require.NoError(t, h.restoreMemberBindings(t.Context(), s, "member", []string{"adv"}))
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, map[string][]string{"outsider": {"no-idle"}, "member": {"adv"}}, cfg.Spec.OneOf.Users)
	assert.Equal(t, cfg.ResourceVersion, s.config.ResourceVersion)
}

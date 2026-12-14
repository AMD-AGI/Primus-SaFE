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
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

func memberTier(name string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.PolicySpec{Rules: rules}}
	v1.SetLabel(p, v1.PolicyTierLabel, v1.TrueStr)
	return p
}

// memberPolicyFixture returns a handler with workspace ws-a, whose config binds the tier basic by
// default, and ws-b without a config; a manager of ws-a, a system administrator, a member of both
// and an outsider of ws-a; the tiers basic and adv.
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
		memberTier("basic", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8", CPU: "100"}}),
		memberTier("adv", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"},
			MaxRuntime: map[string]int{"Train": 7200, "CICD": 43200}, IdleTime: "1h"}),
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

func setPersonal(personal view.MemberPersonal) view.PutMemberPolicyRequest {
	return view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Personal: &personal}}
}

// The tier goes to allOf.users and the personal values to one personal policy at oneOf.users.
func TestPutMemberPolicyTierAndPersonal(t *testing.T) {
	h := memberPolicyFixture(t)
	rsp := callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier: strPtr("adv")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier: strPtr("adv"),
		Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{"Train": 86400},
			IdleTime: "4h", LowUtilizationExempt: true},
	}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.MemberPolicy{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "adv", got.Tier)
	assert.Equal(t, "basic", got.InheritedTier)
	assert.Equal(t, view.EffectiveResources{GPU: "32", GPUPolicy: "ws-a-member", CPU: "100", CPUPolicy: "basic"}, got.MaxResources)
	assert.Equal(t, &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{"Train": 86400},
		IdleTime: "4h", LowUtilizationExempt: true}, got.Personal)

	cfg := storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, map[string][]string{"member": {"adv"}}, cfg.Spec.AllOf.Users)
	assert.Equal(t, map[string][]string{"member": {"ws-a-member"}}, cfg.Spec.OneOf.Users)
	personal, err := h.getPolicyObject(t.Context(), "ws-a-member")
	require.NoError(t, err)
	assert.True(t, personal.IsPersonal())
	assert.Equal(t, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{"Train": 86400},
		IdleTime: "4h", LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}}, personal.Spec.Rules)
	assert.Empty(t, personal.Spec.WorkloadKinds)
	assert.Equal(t, "member", v1.GetLabel(personal, v1.PolicyUserLabel))
	assert.Equal(t, "ws-a", v1.GetLabel(personal, v1.PolicyWorkspaceLabel))
	assert.Equal(t, v1.TrueStr, v1.GetAnnotation(personal, v1.PolicyTeamCountedAnnotation))

	// Back to the default tier; the personal policy stays.
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Nil(t, cfg.Spec.AllOf.Users)
	assert.Equal(t, map[string][]string{"member": {"ws-a-member"}}, cfg.Spec.OneOf.Users)

	// Dropping a personal value drops it from the policy; dropping all of them removes the policy.
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", setPersonal(view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}}))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	personal, err = h.getPolicyObject(t.Context(), "ws-a-member")
	require.NoError(t, err)
	assert.Equal(t, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "32"}}, personal.Spec.Rules)
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", setPersonal(view.MemberPersonal{}))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Nil(t, cfg.Spec.OneOf)
	_, err = h.getPolicyObject(t.Context(), "ws-a-member")
	assert.Error(t, err)
}

// Personal values only relax the member's quota; a lower quota is a lower tier.
func TestPutMemberPolicyPersonalOnlyRelaxes(t *testing.T) {
	h := memberPolicyFixture(t)
	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv")}}).Code)
	for name, c := range map[string]struct {
		personal view.MemberPersonal
		want     string
	}{
		"gpu": {view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "8"}},
			"personal.maxResources.gpu: 8 does not relax the quota 16; to tighten it, clear the personal value and bind a lower tier"},
		"equal":   {view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "16"}}, "does not relax the quota 16"},
		"runtime": {view.MemberPersonal{MaxRuntime: map[string]int{"Train": 3600}}, "personal.maxRuntime[Train]: 3600 does not relax the quota 7200"},
		"idle":    {view.MemberPersonal{IdleTime: "abc"}, "personal.idleTime: invalid duration"},
	} {
		rsp := callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(c.personal))
		assert.Equal(t, http.StatusBadRequest, rsp.Code, name)
		assert.Contains(t, rsp.Body.String(), c.want, name)
	}
	// Moving to a lower tier in the same change checks against that tier.
	rsp := callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier: strPtr(""), Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "12"}}}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	// A resource value with no quota from the policies, and -1, are accepted: a system administrator's
	// keeps the member out of the team totals.
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(view.MemberPersonal{
		MaxResources: &v1.ResourceCap{GPU: v1.NoLimitStr, Memory: "64"}}))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	// A runtime or idle time no policy limits has no effect and is refused.
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(view.MemberPersonal{
		MaxRuntime: map[string]int{"Train": v1.NoLimit}, IdleTime: "4h"}))
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "personal.maxRuntime[Train]: -1 has no effect, no policy limits it")
	assert.Contains(t, rsp.Body.String(), "personal.idleTime: 4h has no effect, no policy limits it")
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier: strPtr("adv"), Personal: &view.MemberPersonal{MaxRuntime: map[string]int{"Train": v1.NoLimit}}}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
}

// A system administrator or a manager of the workspace changes any member, the manager included;
// only a system administrator changes a tier.
func TestPutMemberPolicyPermissions(t *testing.T) {
	h := memberPolicyFixture(t)
	change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv")}}
	own := setPersonal(view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "12"}})
	assert.Equal(t, http.StatusOK, callMemberPolicy(h, "manager", "ws-a", "manager", own).Code, "themselves too")
	for _, member := range []string{"manager", "member"} {
		rsp := callMemberPolicy(h, "manager", "ws-a", member, change)
		assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())
		assert.Contains(t, rsp.Body.String(), "only a system administrator changes a member's tier")
	}
	assert.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "manager", change).Code)
	assert.Equal(t, http.StatusOK, callMemberPolicy(h, "manager", "ws-a", "manager", change).Code, "the tier sent again unchanged")
	assert.Equal(t, http.StatusForbidden, callMemberPolicy(h, "manager", "ws-b", "member", own).Code, "only managed workspaces")
	assert.Equal(t, http.StatusForbidden, callMemberPolicy(h, "member", "ws-a", "member", change).Code)
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "outsider", change).Code, "members only")
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("missing")}}).Code)

	// A config changed since it was read is a conflict.
	stale := change
	stale.ResourceVersion = "1"
	assert.Equal(t, http.StatusConflict, callMemberPolicy(h, "admin", "ws-a", "member", stale).Code)
}

func TestPutMemberPolicyCreatesInheritingConfig(t *testing.T) {
	h := memberPolicyFixture(t)
	rsp := callMemberPolicy(h, "admin", "ws-b", "member", setPersonal(view.MemberPersonal{
		MaxResources: &v1.ResourceCap{GPU: "32", Memory: "64"}}))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg := storedConfig(t, h, "workspace-ws-b")
	assert.Equal(t, []string{"basic"}, cfg.Spec.AllOf.Default, "keeps what the cluster config binds")
	assert.Equal(t, []string{"ws-b-member"}, cfg.Spec.OneOf.Users["member"])
	personal, err := h.getPolicyObject(t.Context(), "ws-b-member")
	require.NoError(t, err)
	assert.Equal(t, "64Gi", personal.Spec.Rules.MaxResources.Memory)
	assert.Empty(t, v1.GetAnnotation(personal, v1.PolicyTeamCountedAnnotation))
}

func TestListMemberPolicies(t *testing.T) {
	h := memberPolicyFixture(t)
	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv")}}).Code)

	rsp := listMemberPolicies(h, "manager", "ws-a", "outsider,admin,member")
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.ListMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "workspace-ws-a", got.Config)
	assert.NotEmpty(t, got.ResourceVersion)
	assert.Equal(t, "basic", got.DefaultTier)
	assert.Equal(t, []view.WorkspaceTeamPolicy{}, got.Teams)
	assert.False(t, got.QuotaFromPolicies)
	require.Len(t, got.Items, 1, "the users query names members only")
	assert.Equal(t, "member", got.Items[0].User)
	assert.Equal(t, "adv", got.Items[0].Tier)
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
		Change: view.MemberPolicyChange{Tier: strPtr("adv")}})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, "manager")
	c.Set(common.Name, "ws-a")
	h.BatchMemberPolicies(c)
	assert.Equal(t, http.StatusForbidden, rsp.Code, "only a system administrator sets tiers: "+rsp.Body.String())

	rsp = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, "admin")
	c.Set(common.Name, "ws-a")
	h.BatchMemberPolicies(c)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.BatchMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	require.Len(t, got.Results, 3)
	assert.Empty(t, got.Results[0].Error)
	assert.Empty(t, got.Results[1].Error)
	assert.Contains(t, got.Results[2].Error, "not a member")
	assert.Equal(t, map[string][]string{"member": {"adv"}, "manager": {"adv"}},
		storedConfig(t, h, "workspace-ws-a").Spec.AllOf.Users)

	raw, _ = json.Marshal(view.BatchMemberPolicyRequest{Users: []string{"member"},
		Change: view.MemberPolicyChange{Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}}}})
	rsp = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, "admin")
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
	change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv")}}
	rsp := callMemberPolicy(h, "admin", "ws-b", "member", change)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	rsp = callWorkspaceTiers(h, "admin", "ws-b", view.PutWorkspaceTiersRequest{Default: strPtr("adv")})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(h.Get(t.Context(), client.ObjectKey{Name: "workspace-ws-b"}, &v1.PolicyConfig{})))
}

// A tier of another cluster and a policy that is not a tier are not offered.
func TestMemberPolicyTierLookup(t *testing.T) {
	h := memberPolicyFixture(t)
	other := memberTier("c2-gpu64", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "64"}})
	v1.SetLabel(other, v1.PolicyTierClusterLabel, "c2")
	require.NoError(t, h.Create(t.Context(), other))
	require.NoError(t, h.Create(t.Context(), &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "plain"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "64"}}}}))
	for _, name := range []string{"c2-gpu64", "plain"} {
		change := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr(name)}}
		rsp := callMemberPolicy(h, "admin", "ws-a", "member", change)
		assert.Equal(t, http.StatusBadRequest, rsp.Code, name)
		assert.Contains(t, rsp.Body.String(), "no tier "+name+" is offered in cluster c1")
		rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr(name)})
		assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	}
}

// The personal policy is checked before anything is written; a change of personal values alone moves
// the config's resourceVersion; a failed binding write undoes the personal policy written, and
// personal policies no longer bound are removed.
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
	taken := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "ws-a-member"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: "1h"}}}
	require.NoError(t, h.Create(t.Context(), taken))
	personal := view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv"),
		Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"},
			MaxRuntime: map[string]int{"Train": 86400}, IdleTime: "2h"}}}
	assert.Equal(t, http.StatusConflict, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	assert.Nil(t, storedConfig(t, h, "workspace-ws-a").Spec.OneOf, "nothing is bound before the personal policy is checked")
	require.NoError(t, h.Delete(t.Context(), taken))

	tooShort := setPersonal(view.MemberPersonal{MaxRuntime: map[string]int{"Train": 1}})
	assert.Equal(t, http.StatusBadRequest, callMemberPolicy(h, "admin", "ws-a", "member", tooShort).Code)

	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	version := storedConfig(t, h, "workspace-ws-a").ResourceVersion
	personal.Personal.MaxResources.GPU = "48"
	require.Equal(t, http.StatusOK, callMemberPolicy(h, "admin", "ws-a", "member", personal).Code)
	assert.NotEqual(t, version, storedConfig(t, h, "workspace-ws-a").ResourceVersion)

	failBindings = true
	other := redactUser("other", v1.DefaultRole)
	commonuser.AssignWorkspace(other, "ws-a")
	require.NoError(t, h.Create(t.Context(), other))
	rsp := callMemberPolicy(h, "admin", "ws-a", "other", personal)
	assert.Equal(t, http.StatusInternalServerError, rsp.Code, rsp.Body.String())
	_, err := h.getPolicyObject(t.Context(), "ws-a-other")
	assert.Error(t, err, "the personal policy written is undone")

	// A personal policy of an older layout bound for the member is replaced and removed.
	failBindings = false
	old := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "ws-a-other-idle-sandbox",
		Labels: map[string]string{v1.PolicyWorkspaceLabel: "ws-a", v1.PolicyUserLabel: "other"}},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: "3h"}}}
	require.NoError(t, h.Create(t.Context(), old))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.OneOf.Users["other"] = []string{old.Name}
	require.NoError(t, h.Update(t.Context(), cfg))
	rsp = callMemberPolicy(h, "admin", "ws-a", "other", personal)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, []string{"ws-a-other"}, storedConfig(t, h, "workspace-ws-a").Spec.OneOf.Users["other"])
	_, err = h.getPolicyObject(t.Context(), old.Name)
	assert.Error(t, err, "the old personal policy is removed")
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

	rsp := callWorkspaceTiers(h, "manager", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("adv")})
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{
		Default: strPtr("adv"), Teams: map[string]string{"t1": "basic", "t2": "adv"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.ListMemberPolicyResponse{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "adv", got.DefaultTier)
	assert.Equal(t, "c1", got.Cluster)
	assert.Equal(t, []view.WorkspaceTeamPolicy{
		{Team: "t1", Tier: "basic", Total: &v1.ResourceCap{GPU: "64"}},
		{Team: "t2", Tier: "adv"},
	}, got.Teams)
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, []string{"adv"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, []string{"basic", "team-total"}, cfg.Spec.AllOf.Teams["t1"])

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Teams: map[string]string{"t1": "", "t2": ""}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-a")
	assert.Equal(t, map[string][]string{"t1": {"team-total"}}, cfg.Spec.AllOf.Teams)

	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("missing")})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	rsp = callWorkspaceTiers(h, "admin", "ws-a", view.PutWorkspaceTiersRequest{Default: strPtr("basic"), ResourceVersion: "1"})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())

	rsp = callWorkspaceTiers(h, "admin", "ws-b", view.PutWorkspaceTiersRequest{Teams: map[string]string{"t1": "adv"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	cfg = storedConfig(t, h, "workspace-ws-b")
	assert.Equal(t, []string{"basic"}, cfg.Spec.AllOf.Default)
	assert.Equal(t, []string{"adv"}, cfg.Spec.AllOf.Teams["t1"])
}

// A workspace manager's personal values, their own included, stay within the workspace's hard limits
// and count against the team totals; a system administrator's do neither, and a tier change keeps
// how they count.
func TestPutMemberPolicyManagerLimits(t *testing.T) {
	h := memberPolicyFixture(t)
	hard := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "hard"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{"Train": 7200}}}}
	require.NoError(t, h.Create(t.Context(), hard))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Default = append(cfg.Spec.AllOf.Default, "hard")
	require.NoError(t, h.Update(t.Context(), cfg))
	set := func(user, member string, personal view.MemberPersonal) *httptest.ResponseRecorder {
		return callMemberPolicy(h, user, "ws-a", member, setPersonal(personal))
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
		for _, member := range []string{"member", "manager"} {
			rsp := set("manager", member, over)
			assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
			assert.Contains(t, rsp.Body.String(), "is above the limit")
		}
	}
	rsp := set("manager", "manager", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "12"}})
	require.Equal(t, http.StatusOK, rsp.Code, "a manager sets their own values within the limits: "+rsp.Body.String())
	rsp = set("manager", "member", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "12"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, counted())

	rsp = set("admin", "member", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.False(t, counted())
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.False(t, counted(), "a tier change keeps how the values count")
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", view.PutMemberPolicyRequest{
		MemberPolicyChange: view.MemberPolicyChange{Tier: strPtr("adv"),
			Personal: &view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}}}})
	require.Equal(t, http.StatusOK, rsp.Code, "the values sent again unchanged are not checked: "+rsp.Body.String())
	assert.False(t, counted(), "the values sent again unchanged keep how they count")
	rsp = set("manager", "member", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "32"}, MaxRuntime: map[string]int{"Train": 7201}})
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "only a system administrator changes them")
	require.Equal(t, http.StatusOK, set("admin", "member", view.MemberPersonal{}).Code)

	// Only a system administrator exempts a member from a low utilization reclaim of the workspace.
	reclaim := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "reclaim"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Rules: []v1.LowUtilizationRule{{Threshold: 10, Window: "1h"}}}}}}
	require.NoError(t, h.Create(t.Context(), reclaim))
	cfg = storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Default = append(cfg.Spec.AllOf.Default, "reclaim")
	require.NoError(t, h.Update(t.Context(), cfg))
	exempt := view.MemberPersonal{LowUtilizationExempt: true}
	rsp = set("manager", "member", exempt)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "only a system administrator exempts a member")
	rsp = set("admin", "member", exempt)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	require.Equal(t, http.StatusOK, set("admin", "member", view.MemberPersonal{}).Code)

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
	rsp = set("manager", "member", view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "8"}})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "Policy team-hard")
}

// A limit a system administrator binds for the member at allOf.users is a hard limit too: a
// workspace manager's personal values stay within it, and a tier change keeps it.
func TestPutMemberPolicyUserHardLimit(t *testing.T) {
	h := memberPolicyFixture(t)
	userHard := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "user-hard"}, Spec: v1.PolicySpec{
		Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "12"}}}}
	require.NoError(t, h.Create(t.Context(), userHard))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Users = map[string][]string{"member": {"user-hard"}}
	require.NoError(t, h.Update(t.Context(), cfg))

	rsp := callMemberPolicy(h, "admin", "ws-a", "member", view.PutMemberPolicyRequest{MemberPolicyChange: view.MemberPolicyChange{
		Tier: strPtr("adv")}})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", setPersonal(view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "24"}}))
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "personal.maxResources.gpu: 24 is above the limit 12 of Policy user-hard")
	rsp = callMemberPolicy(h, "manager", "ws-a", "member", setPersonal(view.MemberPersonal{MaxResources: &v1.ResourceCap{CPU: "200"}}))
	require.Equal(t, http.StatusOK, rsp.Code, "a dimension it does not limit: "+rsp.Body.String())
	rsp = callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(view.MemberPersonal{MaxResources: &v1.ResourceCap{GPU: "24"}}))
	require.Equal(t, http.StatusOK, rsp.Code, "a system administrator's values are not held to it: "+rsp.Body.String())
	assert.Equal(t, []string{"adv", "user-hard"}, storedConfig(t, h, "workspace-ws-a").Spec.AllOf.Users["member"])
}

// A value the same as the stored one is not checked again: the migration stores resource values
// equal to the member's tier, and the other values of such a policy can still change.
func TestPutMemberPolicyKeepsUnchangedValues(t *testing.T) {
	h := memberPolicyFixture(t)
	migrated := migrate.NewPersonalPolicy("ws-a", "member", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"}}, false)
	require.NoError(t, h.Create(t.Context(), migrated))
	cfg := storedConfig(t, h, "workspace-ws-a")
	cfg.Spec.AllOf.Users = map[string][]string{"member": {"adv"}}
	cfg.Spec.OneOf = &v1.PolicyBindings{Users: map[string][]string{"member": {migrated.Name}}}
	require.NoError(t, h.Update(t.Context(), cfg))

	rsp := callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(view.MemberPersonal{
		MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{"Train": 14400}}))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := view.MemberPolicy{}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.True(t, got.PersonalByAdmin)
	p, err := h.getPolicyObject(t.Context(), migrated.Name)
	require.NoError(t, err)
	assert.Equal(t, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{"Train": 14400}}, p.Spec.Rules)
	assert.Empty(t, v1.GetAnnotation(p, v1.PolicyTeamCountedAnnotation), "still kept out of the team totals")

	rsp = callMemberPolicy(h, "admin", "ws-a", "member", setPersonal(view.MemberPersonal{
		MaxResources: &v1.ResourceCap{GPU: "12"}, MaxRuntime: map[string]int{"Train": 14400}}))
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "personal.maxResources.gpu: 12 does not relax the quota 16")
	assert.NotContains(t, rsp.Body.String(), "maxRuntime", "the unchanged runtime is not checked again")
}

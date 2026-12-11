/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

func qosRequest(t *testing.T, h *Handler, user, method, name string, body any) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	raw, err := json.Marshal(body)
	assert.NoError(t, err)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(method, "/", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user)
	c.Set(common.Name, name)
	switch method {
	case http.MethodPost:
		h.CreateQos(c)
	case http.MethodPut:
		h.UpdateQos(c)
	case http.MethodDelete:
		h.DeleteQos(c)
	default:
		h.GetQos(c)
	}
	return rsp
}

func storedQos(t *testing.T, h *Handler, name string) *v1.Qos {
	t.Helper()
	qos := &v1.Qos{}
	err := h.Get(t.Context(), client.ObjectKey{Name: name}, qos)
	assert.NoError(t, err)
	return qos
}

func TestQosCreateUpdateAndGet(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	body := view.PutQosRequest{
		MaxResources: &v1.ResourceCap{Memory: "512", CPU: "16"},
		MaxRuntime:   map[string]int{string(v1.TrainScope): 7200, string(v1.InferScope): 3600},
	}
	rsp := qosRequest(t, h, user.Name, http.MethodPost, "c1", body)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	created := storedQos(t, h, "c1")
	assert.Equal(t, "512Gi", created.Spec.MaxResources.Memory)
	assert.Equal(t, 7200, created.Spec.MaxRuntime[string(v1.TrainScope)])

	rsp = qosRequest(t, h, user.Name, http.MethodPost, "c1", body)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())

	rsp = qosRequest(t, h, user.Name, http.MethodPost, "default", body)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	rsp = qosRequest(t, h, user.Name, http.MethodPut, "missing", body)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())

	update := view.PutQosRequest{
		MaxResources: &v1.ResourceCap{CPU: "16"},
		MaxRuntime:   map[string]int{string(v1.TrainScope): 7200},
	}
	rsp = qosRequest(t, h, user.Name, http.MethodPut, "c1", update)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	updated := storedQos(t, h, "c1")
	assert.Empty(t, updated.Spec.MaxResources.Memory)
	_, inferLeft := updated.Spec.MaxRuntime[string(v1.InferScope)]
	assert.False(t, inferLeft)
	assert.Equal(t, 7200, updated.Spec.MaxRuntime[string(v1.TrainScope)])

	rsp = qosRequest(t, h, user.Name, http.MethodGet, "c1", nil)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var got view.QosResponse
	assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "c1", got.Name)
	assert.Equal(t, "16", got.MaxResources.CPU)
}

func TestQosUpdateClearsEveryTimeout(t *testing.T) {
	existing := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "c1"},
		Spec:       v1.QosSpec{MaxRuntime: map[string]int{string(v1.RayScope): 1800}},
	}
	h, user := newAdminHandlerWithObjects(existing)
	rsp := qosRequest(t, h, user.Name, http.MethodPut, "c1", view.PutQosRequest{
		MaxResources: &v1.ResourceCap{GPU: "8"},
	})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	updated := storedQos(t, h, "c1")
	assert.Empty(t, updated.Spec.MaxRuntime)
	assert.Equal(t, "8", updated.Spec.MaxResources.GPU)
}

func TestQosListAndDeleteRemovesOne(t *testing.T) {
	h, user := newAdminHandlerWithObjects(
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws2"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "2"}}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "1"}}},
	)
	rsp := qosCall(t, h, user.Name, "ignored", http.MethodGet, nil, h.ListQos)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var listed view.ListQosResponse
	assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &listed))
	if assert.Len(t, listed.Items, 3) {
		assert.Equal(t, "default", listed.Items[0].Name)
		assert.Equal(t, "ws1", listed.Items[1].Name)
		assert.Equal(t, "ws2", listed.Items[2].Name)
	}

	rsp = qosCall(t, h, user.Name, "ws1", http.MethodDelete, nil, h.DeleteQos)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Error(t, h.Get(t.Context(), client.ObjectKey{Name: "ws1"}, &v1.Qos{}))

	rsp = qosCall(t, h, user.Name, "default", http.MethodDelete, nil, h.DeleteQos)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Error(t, h.Get(t.Context(), client.ObjectKey{Name: "default"}, &v1.Qos{}))

	rsp = qosCall(t, h, user.Name, "missing", http.MethodDelete, nil, h.DeleteQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, "nobody", "", http.MethodGet, nil, h.ListQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, "nobody", "ws2", http.MethodGet, nil, h.GetQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, user.Name, "ws2", http.MethodGet, nil, h.GetQos)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, user.Name, "absent", http.MethodGet, nil, h.GetQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
}

func TestQosCreateRejectsBadInput(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	rsp := qosCall(t, h, user.Name, "c1", http.MethodPost, []byte("{"), h.CreateQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, user.Name, "", http.MethodPost, view.PutQosRequest{}, h.CreateQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosRequest(t, h, user.Name, http.MethodPost, "c1", view.PutQosRequest{
		MaxRuntime: map[string]int{"Nope": 10},
	})
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosRequest(t, h, "nobody", http.MethodPost, "c1", view.PutQosRequest{})
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
}

func TestQosTeamsAreStoredNormalizedAndReplaced(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	body := view.PutQosRequest{
		MaxResources: &v1.ResourceCap{GPU: "8"},
		Teams: map[string]v1.TeamQosScope{
			"infra": {MaxResources: &v1.ResourceCap{Memory: "64", GPU: " 2 "}},
			"empty": {MaxResources: &v1.ResourceCap{}},
		},
	}
	rsp := qosRequest(t, h, user.Name, http.MethodPost, "c1", body)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	created := storedQos(t, h, "c1")
	assert.Len(t, created.Spec.Teams, 1)
	assert.Equal(t, "64Gi", created.Spec.Teams["infra"].MaxResources.Memory)
	assert.Equal(t, "2", created.Spec.Teams["infra"].MaxResources.GPU)

	rsp = qosRequest(t, h, user.Name, http.MethodPut, "c1", view.PutQosRequest{
		Teams: map[string]v1.TeamQosScope{"llm": {MaxResources: &v1.ResourceCap{GPU: "4"}}},
	})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	updated := storedQos(t, h, "c1")
	assert.Len(t, updated.Spec.Teams, 1)
	assert.Equal(t, "4", updated.Spec.Teams["llm"].MaxResources.GPU)

	rsp = qosRequest(t, h, user.Name, http.MethodPut, "c1", view.PutQosRequest{})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Empty(t, storedQos(t, h, "c1").Spec.Teams)
}

func TestQosRejectsBadTeams(t *testing.T) {
	h, user := newAdminHandlerWithObjects()
	for name, teams := range map[string]map[string]v1.TeamQosScope{
		"bad id":    {"Bad_Team": {MaxResources: &v1.ResourceCap{GPU: "1"}}},
		"bad value": {"infra": {MaxResources: &v1.ResourceCap{GPU: "x"}}},
	} {
		rsp := qosRequest(t, h, user.Name, http.MethodPost, "c1", view.PutQosRequest{Teams: teams})
		assert.NotEqual(t, http.StatusOK, rsp.Code, name+": "+rsp.Body.String())
	}
}

func qosCall(t *testing.T, h *Handler, user, name, method string, body any, fn func(*gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var raw []byte
	switch typed := body.(type) {
	case nil:
	case []byte:
		raw = typed
	default:
		var err error
		raw, err = json.Marshal(typed)
		assert.NoError(t, err)
	}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(method, "/", bytes.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user)
	c.Set(common.Name, name)
	fn(c)
	return rsp
}

// TestWorkloadTimeoutAboveQosNeedsLongRuntime verifies that an update to a timeout above the
// qos limit, or to no timeout, is allowed with the long-runtime grant and denied without it.
func TestWorkloadTimeoutAboveQosNeedsLongRuntime(t *testing.T) {
	f := newAccessFixture(t)
	assert.NoError(t, f.cli.Create(t.Context(), &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec:       v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 7200}},
	}))
	update := func(userId string, timeout int) error {
		requestUser := &v1.User{}
		assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userId}, requestUser))
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "w-" + userId, Labels: map[string]string{
				v1.WorkspaceIdLabel: "ws1", v1.UserIdLabel: userId,
			}},
			Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
				Timeout:          &[]int{3600}[0],
			},
		}
		roles := f.h.accessController.GetRoles(t.Context(), requestUser)
		_, err := f.h.authWorkloadUpdate(f.ctx(userId, workload.Name, ""), workload, requestUser, roles,
			&view.PatchWorkloadRequest{Timeout: &timeout})
		return err
	}
	assert.NoError(t, update(userAdmin, 0))
	assert.NoError(t, update(userAdmin, 9000))
	assert.NoError(t, update(userDefault, 1800))
	err := update(userDefault, 9000)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
	assert.ErrorContains(t, err, "above the limit of 2h for Train workloads")
	assert.ErrorContains(t, err, "workload/long-runtime")
}

func TestUserQosPatchKeepsWorkspacesOnly(t *testing.T) {
	f := newAccessFixture(t)
	target := &v1.User{}
	assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userDefault}, target))
	qos := &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{GPU: "1"}},
	}}
	_, err := f.h.authUserUpdate(f.ctx(userDefault, userDefault, ""), target, &view.PatchUserRequest{Qos: qos})
	assert.Error(t, err)
	changed, err := f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, &view.PatchUserRequest{Qos: qos})
	assert.NoError(t, err)
	assert.True(t, changed)
	applyUserPatch(target, &view.PatchUserRequest{Qos: qos})
	if assert.NotNil(t, target.Spec.Qos) {
		assert.Equal(t, "1", target.Spec.Qos.Workspaces["ws1"].MaxResources.GPU)
	}
	applyUserPatch(target, &view.PatchUserRequest{Qos: &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{Memory: "64", GPU: "1"}},
	}}})
	assert.Equal(t, "64Gi", target.Spec.Qos.Workspaces["ws1"].MaxResources.Memory)
	applyUserPatch(target, &view.PatchUserRequest{Qos: &v1.UserQos{}})
	assert.Nil(t, target.Spec.Qos)
	_, err = f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, &view.PatchUserRequest{
		Qos: &v1.UserQos{MaxResources: &v1.ResourceCap{GPU: "4"}},
	})
	assert.Error(t, err)
}

// enablePolicyMaxRuntime turns workload.policy_max_runtime_enable on for one test.
func enablePolicyMaxRuntime(t *testing.T) {
	commonconfig.SetValue("workload.policy_max_runtime_enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("workload.policy_max_runtime_enable") })
}

func TestQosMaxRuntimeIsReadOnlyWithPolicies(t *testing.T) {
	enablePolicyMaxRuntime(t)
	twelveHours := map[string]int{string(v1.TrainScope): 43200}
	workspace := func(name string) *v1.Workspace {
		return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	}
	withQos := func(name string) *v1.Qos {
		return &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.QosSpec{MaxRuntime: twelveHours}}
	}
	migrated := &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "workspace-moved", Annotations: map[string]string{
			v1.PolicyRuntimeMigratedAtAnnotation: "2026-12-28T08:00:00Z",
		}},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "moved"}},
	}
	h, user := newAdminHandlerWithObjects(workspace("moved"), withQos("moved"), migrated,
		workspace("pending"), withQos("pending"), workspace("fresh"), withQos("gone"))
	fromPolicies := func(name string) bool {
		rsp := qosRequest(t, h, user.Name, http.MethodGet, name, nil)
		assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		got := view.QosResponse{}
		assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
		return got.MaxRuntimeFromPolicies
	}

	// A migrated workspace: the other fields stay editable when maxRuntime is sent unchanged.
	assert.True(t, fromPolicies("moved"))
	rsp := qosRequest(t, h, user.Name, http.MethodPut, "moved", view.PutQosRequest{
		MaxResources: &v1.ResourceCap{GPU: "8"}, MaxRuntime: twelveHours,
	})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, "8", storedQos(t, h, "moved").Spec.MaxResources.GPU)
	for _, body := range []view.PutQosRequest{
		{MaxRuntime: map[string]int{string(v1.TrainScope): 3600}},
		{MaxResources: &v1.ResourceCap{GPU: "8"}},
	} {
		rsp = qosRequest(t, h, user.Name, http.MethodPut, "moved", body)
		assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
		assert.Contains(t, rsp.Body.String(), "the timeout ceilings of workspace moved are set through Policies now")
	}
	rsp = qosRequest(t, h, user.Name, http.MethodDelete, "moved", nil)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Equal(t, twelveHours, storedQos(t, h, "moved").Spec.MaxRuntime)

	// A workspace not migrated yet keeps its Qos ceilings, which stay editable.
	assert.False(t, fromPolicies("pending"))
	rsp = qosRequest(t, h, user.Name, http.MethodPut, "pending", view.PutQosRequest{
		MaxRuntime: map[string]int{string(v1.TrainScope): 7200},
	})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	// A workspace without Qos ceilings takes them from Policies.
	rsp = qosRequest(t, h, user.Name, http.MethodPost, "fresh", view.PutQosRequest{MaxRuntime: twelveHours})
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	rsp = qosRequest(t, h, user.Name, http.MethodPost, "fresh", view.PutQosRequest{MaxResources: &v1.ResourceCap{GPU: "8"}})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, fromPolicies("fresh"))

	// The Qos of a workspace that is gone applies to nothing and can be deleted.
	assert.False(t, fromPolicies("gone"))
	rsp = qosRequest(t, h, user.Name, http.MethodDelete, "gone", nil)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	// The list tells the console that timeouts are set through Policies.
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	out, err := h.listQos(c)
	assert.NoError(t, err)
	assert.True(t, out.(*view.ListQosResponse).PolicyMaxRuntime)
}

func TestUserQosRejectsNewPersonalRuntimeWithPolicies(t *testing.T) {
	enablePolicyMaxRuntime(t)
	f := newAccessFixture(t)
	target := &v1.User{}
	assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userDefault}, target))
	_, err := f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, &view.PatchUserRequest{
		Qos: &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
			"ws1": {MaxRuntime: map[string]int{string(v1.TrainScope): 7200}},
		}},
	})
	assert.ErrorContains(t, err, "qos.workspaces[ws1].maxRuntime[Train]: personal timeout ceilings are no longer supported")
	changed, err := f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, &view.PatchUserRequest{
		Qos: &v1.UserQos{Workspaces: map[string]v1.UserQosScope{"ws1": {MaxResources: &v1.ResourceCap{GPU: "1"}}}},
	})
	assert.NoError(t, err)
	assert.True(t, changed)
}

// TestWorkloadTimeoutAbovePolicyNeedsLongRuntime verifies that once the workspace's config holds
// the timeout ceilings, the ceiling comes from its policies and no longer from its qos.
func TestWorkloadTimeoutAbovePolicyNeedsLongRuntime(t *testing.T) {
	enablePolicyMaxRuntime(t)
	f := newAccessFixture(t)
	oneHour := 3600
	assert.NoError(t, f.cli.Create(t.Context(), &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "c1"},
	}))
	assert.NoError(t, f.cli.Create(t.Context(), &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec:       v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 43200}},
	}))
	assert.NoError(t, f.cli.Create(t.Context(), &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: "pt-1h"},
		Spec:       v1.PolicySpec{WorkloadKinds: []string{common.PytorchJobKind}, Rules: v1.PolicyRules{MaxRuntime: &oneHour}},
	}))
	assert.NoError(t, f.cli.Create(t.Context(), &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws1", Annotations: map[string]string{
			v1.PolicyRuntimeMigratedAtAnnotation: "2026-12-28T08:00:00Z",
		}},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws1"},
			AllOf: &v1.PolicyBindings{Default: []string{"pt-1h"}}},
	}))
	requestUser := &v1.User{}
	assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userDefault}, requestUser))
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{
			v1.WorkspaceIdLabel: "ws1", v1.UserIdLabel: userDefault,
		}},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
			Timeout:          &[]int{1800}[0],
		},
	}
	timeout := 5400
	_, err := f.h.authWorkloadUpdate(f.ctx(userDefault, workload.Name, ""), workload, requestUser,
		f.h.accessController.GetRoles(t.Context(), requestUser), &view.PatchWorkloadRequest{Timeout: &timeout})
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
	assert.ErrorContains(t, err, "above the limit of 1h for Train workloads")
}

func TestQosResourcesAreReadOnlyWithPolicies(t *testing.T) {
	gpu := func(n string) *v1.ResourceCap { return &v1.ResourceCap{GPU: n} }
	workspace := func(name string) *v1.Workspace {
		return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	}
	withQos := func(name string) *v1.Qos {
		return &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.QosSpec{MaxResources: gpu("4")}}
	}
	config := func(name, mark string) *v1.PolicyConfig {
		return &v1.PolicyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "workspace-" + name,
				Annotations: map[string]string{v1.PolicyMigratedAtAnnotation: mark}},
			Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: name}},
		}
	}
	h, admin := newAdminHandlerWithObjects(workspace("moved"), withQos("moved"), config("moved", "b:2027-01-18T08:00:00Z"),
		workspace("pending"), withQos("pending"), config("pending", "a:2026-12-15T08:00:00Z"),
		workspace("fresh"), withQos("gone"))
	fromPolicies := func(name string) bool {
		rsp := qosRequest(t, h, admin.Name, http.MethodGet, name, nil)
		assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		got := view.QosResponse{}
		assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
		return got.ResourcesFromPolicies
	}

	// A migrated workspace: the other fields stay editable when the ceilings are sent unchanged.
	assert.True(t, fromPolicies("moved"))
	rsp := qosRequest(t, h, admin.Name, http.MethodPut, "moved", view.PutQosRequest{
		MaxResources: gpu("4"), MaxRuntime: map[string]int{string(v1.TrainScope): 7200}})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	for _, body := range []view.PutQosRequest{
		{MaxResources: gpu("8")},
		{MaxResources: gpu("4"), Teams: map[string]v1.TeamQosScope{"t1": {MaxResources: gpu("16")}}},
	} {
		rsp = qosRequest(t, h, admin.Name, http.MethodPut, "moved", body)
		assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
		assert.Contains(t, rsp.Body.String(), "the resource ceilings of workspace moved are set through Policies now")
	}
	rsp = qosRequest(t, h, admin.Name, http.MethodDelete, "moved", nil)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	assert.Equal(t, "4", storedQos(t, h, "moved").Spec.MaxResources.GPU)

	// A workspace not migrated yet keeps its Qos ceilings, which stay editable.
	assert.False(t, fromPolicies("pending"))
	rsp = qosRequest(t, h, admin.Name, http.MethodPut, "pending", view.PutQosRequest{MaxResources: gpu("8")})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	// So does a workspace without Qos ceilings until it is migrated, so the release alone changes
	// nothing for the console.
	rsp = qosRequest(t, h, admin.Name, http.MethodPost, "fresh", view.PutQosRequest{MaxResources: gpu("8")})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.False(t, fromPolicies("fresh"))

	// The Qos of a workspace that is gone applies to nothing and can be deleted.
	assert.False(t, fromPolicies("gone"))
	rsp = qosRequest(t, h, admin.Name, http.MethodDelete, "gone", nil)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	// The users' own ceilings follow their workspace.
	target := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "target"}, Spec: v1.UserSpec{Qos: &v1.UserQos{
		Workspaces: map[string]v1.UserQosScope{"moved": {MaxResources: gpu("32")}}}}}
	assert.NoError(t, h.Create(t.Context(), target))
	own := func(caps map[string]string) error {
		q := &v1.UserQos{Workspaces: map[string]v1.UserQosScope{}}
		for ws, n := range caps {
			q.Workspaces[ws] = v1.UserQosScope{MaxResources: gpu(n)}
		}
		return h.rejectPersonalQuotaChange(t.Context(), target, q)
	}
	assert.NoError(t, own(map[string]string{"moved": "32"}))
	assert.NoError(t, own(map[string]string{"moved": "32", "pending": "2"}))
	assert.ErrorContains(t, own(map[string]string{"moved": "64"}),
		"qos.workspaces[moved].maxResources: the resource ceilings of the workspace are set through Policies now")
	assert.ErrorContains(t, own(map[string]string{}), "qos.workspaces[moved].maxResources")
	assert.NoError(t, own(map[string]string{"moved": "32", "fresh": "2"}))
	assert.NoError(t, own(map[string]string{"moved": "32", "gone": "2"}))
}

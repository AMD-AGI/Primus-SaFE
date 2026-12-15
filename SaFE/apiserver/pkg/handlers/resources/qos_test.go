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
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/policytest"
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

func TestQosListAndGet(t *testing.T) {
	h, user := newAdminHandlerWithObjects(
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws2"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "2"}}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "1"}}},
	)
	rsp := qosCall(t, h, user.Name, "ignored", http.MethodGet, nil, h.ListQos)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var listed view.ListQosResponse
	assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &listed))
	assert.True(t, listed.PolicyMaxRuntime)
	if assert.Len(t, listed.Items, 3) {
		assert.Equal(t, "default", listed.Items[0].Name)
		assert.Equal(t, "ws1", listed.Items[1].Name)
		assert.Equal(t, "ws2", listed.Items[2].Name)
		assert.True(t, listed.Items[0].MaxRuntimeFromPolicies)
	}

	rsp = qosRequest(t, h, user.Name, http.MethodGet, "ws2", nil)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var got view.QosResponse
	assert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	assert.Equal(t, "2", got.MaxResources.GPU)

	rsp = qosCall(t, h, "nobody", "", http.MethodGet, nil, h.ListQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, "nobody", "ws2", http.MethodGet, nil, h.GetQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, h, user.Name, "absent", http.MethodGet, nil, h.GetQos)
	assert.NotEqual(t, http.StatusOK, rsp.Code, rsp.Body.String())
}

// The Qos no longer applies: every write is refused and the stored Qos is left as it is.
func TestQosWritesAreRefused(t *testing.T) {
	h, user := newAdminHandlerWithObjects(
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}}})
	body := view.PutQosRequest{MaxResources: &v1.ResourceCap{GPU: "16"}}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		for _, name := range []string{"ws1", "new"} {
			rsp := qosRequest(t, h, user.Name, method, name, body)
			assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
			assert.Contains(t, rsp.Body.String(), "the Qos no longer applies")
		}
		rsp := qosRequest(t, h, "nobody", method, "ws1", body)
		assert.NotEqual(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	}
	assert.Equal(t, "8", storedQos(t, h, "ws1").Spec.MaxResources.GPU)
	assert.Error(t, h.Get(t.Context(), client.ObjectKey{Name: "new"}, &v1.Qos{}))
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

// TestWorkloadTimeoutAbovePolicyNeedsLongRuntime verifies that an update to a timeout above the
// policy ceiling is allowed with the long-runtime grant and denied without it; the Qos is not read.
func TestWorkloadTimeoutAbovePolicyNeedsLongRuntime(t *testing.T) {
	f := newAccessFixture(t)
	for _, o := range []client.Object{
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}},
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
			Spec: v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 43200}}},
		&v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "pt-1h"},
			Spec: v1.PolicySpec{WorkloadKinds: []string{common.PytorchJobKind},
				Rules: v1.PolicyRules{MaxRuntime: map[string]int{string(v1.TrainScope): 3600}}}},
		&v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws1"},
			Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws1"},
				AllOf: &v1.PolicyBindings{Default: []string{"pt-1h"}}}},
	} {
		assert.NoError(t, f.cli.Create(t.Context(), o))
	}
	update := func(userId string, timeout int) error {
		requestUser := &v1.User{}
		assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userId}, requestUser))
		workload := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "w-" + userId, Labels: map[string]string{
				v1.WorkspaceIdLabel: "ws1", v1.UserIdLabel: userId,
			}},
			Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind},
				Timeout:          &[]int{1800}[0],
			},
		}
		roles := f.h.accessController.GetRoles(t.Context(), requestUser)
		_, err := f.h.authWorkloadUpdate(f.ctx(userId, workload.Name, ""), workload, requestUser, roles,
			&view.PatchWorkloadRequest{Timeout: &timeout})
		return err
	}
	assert.NoError(t, update(userAdmin, 0))
	assert.NoError(t, update(userAdmin, 9000))
	assert.NoError(t, update(userDefault, 3000))
	rejected := policytest.Rejections("ws1", commonpolicy.RejectTimeout)
	err := update(userDefault, 5400)
	assert.Equal(t, rejected+1, policytest.Rejections("ws1", commonpolicy.RejectTimeout))
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
	assert.ErrorContains(t, err, "above the limit of 1h for Train workloads")
	assert.ErrorContains(t, err, "workload/long-runtime")
}

// A user's own Qos no longer applies: a change is refused, the stored value sent back is accepted.
func TestUserQosWritesAreRefused(t *testing.T) {
	f := newAccessFixture(t)
	target := &v1.User{}
	assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userDefault}, target))
	target.Spec.Qos = &v1.UserQos{Workspaces: map[string]v1.UserQosScope{"ws1": {MaxResources: &v1.ResourceCap{GPU: "1"}}}}
	unchanged := &view.PatchUserRequest{Qos: target.Spec.Qos.DeepCopy()}
	changed := &view.PatchUserRequest{Qos: &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{GPU: "2"}},
	}}}

	_, err := f.h.authUserUpdate(f.ctx(userDefault, userDefault, ""), target, unchanged)
	assert.Error(t, err)
	_, err = f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, changed)
	assert.ErrorContains(t, err, "the Qos no longer applies")
	_, err = f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, &view.PatchUserRequest{Qos: &v1.UserQos{}})
	assert.ErrorContains(t, err, "the Qos no longer applies")
	isChanged, err := f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target, unchanged)
	assert.NoError(t, err)
	assert.False(t, isChanged)

	topLevel := unchanged.Qos.DeepCopy()
	topLevel.MaxResources = &v1.ResourceCap{GPU: "64"}
	topLevel.MaxRuntime = map[string]int{"Train": 999999}
	email := "new@example.com"
	_, err = f.h.authUserUpdate(f.ctx(userAdmin, userDefault, ""), target,
		&view.PatchUserRequest{Qos: topLevel, Email: &email})
	assert.ErrorContains(t, err, "the Qos no longer applies")

	stored := target.Spec.Qos.DeepCopy()
	applyUserPatch(target, &view.PatchUserRequest{Qos: topLevel})
	assert.Equal(t, stored, target.Spec.Qos)
}

func TestChangedQosWorkspaces(t *testing.T) {
	gpu := func(v string) v1.UserQosScope { return v1.UserQosScope{MaxResources: &v1.ResourceCap{GPU: v}} }
	current := &v1.UserQos{Workspaces: map[string]v1.UserQosScope{"a": gpu("1"), "b": gpu("2"), "c": gpu("3")}}
	requested := &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"a": {MaxResources: &v1.ResourceCap{GPU: "1"}, MaxRuntime: map[string]int{}}, "b": gpu("4"), "d": gpu("5")}}
	assert.Equal(t, []string{"b", "c", "d"}, changedQosWorkspaces(current, requested))
	assert.Equal(t, []string{"a", "b", "c"}, changedQosWorkspaces(current, nil))
	assert.Empty(t, changedQosWorkspaces(nil, nil))
}

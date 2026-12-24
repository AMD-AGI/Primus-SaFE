/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"encoding/json"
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

// handlerCall runs a handler as the user, with the name as the path parameter and the body as JSON.
func handlerCall(t *testing.T, h *Handler, user, name, method string, body any, fn func(*gin.Context)) *httptest.ResponseRecorder {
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
// policy ceiling is allowed with the long-runtime grant and denied without it.
func TestWorkloadTimeoutAbovePolicyNeedsLongRuntime(t *testing.T) {
	f := newAccessFixture(t)
	for _, o := range []client.Object{
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}},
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

// TestWorkloadPriorityUpdateNeedsItsGrant verifies that an owner may set low and medium priority, and that any
// value from high up needs the high-priority grant.
func TestWorkloadPriorityUpdateNeedsItsGrant(t *testing.T) {
	f := newAccessFixture(t)
	update := func(userId string, priority int) error {
		requestUser := &v1.User{}
		assert.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userId}, requestUser))
		workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w-" + userId, Labels: map[string]string{
			v1.WorkspaceIdLabel: "ws1", v1.UserIdLabel: userId,
		}}, Spec: v1.WorkloadSpec{Priority: -1}}
		_, err := f.h.authWorkloadUpdate(f.ctx(userId, workload.Name, ""), workload, requestUser,
			f.h.accessController.GetRoles(t.Context(), requestUser), &view.PatchWorkloadRequest{Priority: &priority})
		return err
	}
	assert.NoError(t, update(userDefault, common.LowPriorityInt))
	assert.NoError(t, update(userDefault, common.MedPriorityInt))
	for _, priority := range []int{common.HighPriorityInt, common.HighPriorityInt + 1, 100} {
		assert.True(t, apierrors.IsForbidden(update(userDefault, priority)), "priority %d", priority)
		assert.NoError(t, update(userAdmin, priority), "priority %d", priority)
	}
}

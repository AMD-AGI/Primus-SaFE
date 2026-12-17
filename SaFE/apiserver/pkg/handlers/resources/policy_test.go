/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

func trainLowUtil(threshold int) *v1.LowUtilizationPolicy {
	return &v1.LowUtilizationPolicy{Mode: v1.LowUtilizationAverage,
		Rules: []v1.LowUtilizationRule{{Threshold: threshold, Window: "1h"}}}
}

func TestPolicyPut(t *testing.T) {
	f := newAccessFixture(t)
	body := view.PutPolicyRequest{WorkloadKinds: []string{common.PytorchJobKind},
		Rules: v1.PolicyRules{LowUtilization: trainLowUtil(10)}}

	rsp := handlerCall(t, f.h, userDefault, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())

	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var created view.PolicyResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &created))
	assert.NotEmpty(t, created.ResourceVersion)

	// Writing again needs the version that was read.
	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	body.ResourceVersion = "999"
	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	body.ResourceVersion = created.ResourceVersion
	body.Rules.LowUtilization = trainLowUtil(20)
	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	stored := &v1.Policy{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: "p1"}, stored))
	assert.Equal(t, 20, stored.Spec.Rules.LowUtilization.Rules[0].Threshold)

	rsp = handlerCall(t, f.h, userAdmin, "Bad_Name", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())

	rsp = handlerCall(t, f.h, userReadonly, "", http.MethodGet, nil, f.h.ListPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var listed view.ListPolicyResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &listed))
	assert.Len(t, listed.Items, 1)

	rsp = handlerCall(t, f.h, userAdmin, "p1", http.MethodDelete, nil, f.h.DeletePolicy)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(f.cli.Get(t.Context(), client.ObjectKey{Name: "p1"}, stored)))
}

func TestPolicyConfigPutAndBindings(t *testing.T) {
	f := newAccessFixture(t)
	body := view.PutPolicyConfigRequest{
		Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
		AllOf:  &v1.PolicyBindings{Default: []string{"p1"}},
	}
	rsp := handlerCall(t, f.h, userAdmin, "c1", http.MethodPut, body, f.h.PutPolicyConfig)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodPut, body, f.h.PutPolicyConfig)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	bind := view.PolicyBindingRequest{Set: "oneOf", Level: "default", Policy: "p2"}
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodPost, bind, f.h.BindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	unbind := view.PolicyBindingRequest{Set: "allOf", Level: "default", Policy: "p1"}
	rsp = handlerCall(t, f.h, userAdmin, "cluster-c1", http.MethodDelete, unbind, f.h.UnbindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	stored := &v1.PolicyConfig{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: "cluster-c1"}, stored))
	assert.Nil(t, stored.Spec.AllOf)
	assert.Equal(t, []string{"p2"}, stored.Spec.OneOf.Default)

	rsp = handlerCall(t, f.h, userAdmin, "", http.MethodGet, nil, f.h.ListPolicyConfig)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var listed view.ListPolicyConfigResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &listed))
	assert.Len(t, listed.Items, 1)
}

func TestChangePolicyBinding(t *testing.T) {
	cfg := &v1.PolicyConfig{}
	user := &view.PolicyBindingRequest{Set: "allOf", Level: "user", Key: "u1", Policy: "p"}
	changed, err := changePolicyBinding(cfg, user, true)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, map[string][]string{"u1": {"p"}}, cfg.Spec.AllOf.Users)
	changed, _ = changePolicyBinding(cfg, user, true)
	assert.False(t, changed)
	changed, _ = changePolicyBinding(cfg, user, false)
	assert.True(t, changed)
	assert.Nil(t, cfg.Spec.AllOf)

	for _, bad := range []view.PolicyBindingRequest{
		{Set: "anyOf", Level: "default", Policy: "p"},
		{Set: "allOf", Level: "group", Policy: "p"},
		{Set: "allOf", Level: "team", Policy: "p"},
		{Set: "allOf", Level: "default", Key: "x", Policy: "p"},
	} {
		_, err = changePolicyBinding(cfg, &bad, true)
		assert.True(t, apierrors.IsBadRequest(err), "%+v", bad)
	}
}

// policyFixture adds a workspace ws1 in cluster c1 whose members are the default user and the
// other user, a policy and the cluster's config.
func policyFixture(t *testing.T) *accessFixture {
	f := newAccessFixture(t)
	ctx := t.Context()
	require.NoError(t, f.cli.Create(ctx, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec: v1.WorkspaceSpec{Cluster: "c1"}}))
	require.NoError(t, f.cli.Create(ctx, &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "lt"},
		Spec: v1.PolicySpec{WorkloadKinds: []string{common.PytorchJobKind},
			Rules: v1.PolicyRules{LowUtilization: trainLowUtil(10)}}}))
	require.NoError(t, f.cli.Create(ctx, &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
			AllOf: &v1.PolicyBindings{Default: []string{"lt"}}}}))
	for _, name := range []string{userDefault, userOther} {
		u := &v1.User{}
		require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: name}, u))
		commonuser.AssignWorkspace(u, "ws1")
		require.NoError(t, f.cli.Update(ctx, u))
	}
	return f
}

func TestEffectivePolicy(t *testing.T) {
	f := policyFixture(t)
	get := func(user, query string) (*view.EffectivePolicyResponse, int) {
		c := f.ctx(user, "ws1", "")
		c.Request.URL.RawQuery = query
		res, err := f.h.getEffectivePolicy(c)
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			return nil, int(status.Status().Code)
		}
		require.NoError(t, err)
		return res.(*view.EffectivePolicyResponse), http.StatusOK
	}
	got, code := get(userDefault, "workloadKind="+common.PytorchJobKind)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, view.EffectiveConfig{Name: "cluster-c1", Source: "cluster"}, got.Config)
	assert.Equal(t, []view.MatchedPolicy{{Policy: "lt", Set: "allOf", Level: "default"}}, got.Matched)
	require.Len(t, got.LowUtilization.AllOf, 1)
	assert.Equal(t, 10, got.LowUtilization.AllOf[0].Value.Rules[0].Threshold)
	assert.Nil(t, got.LowUtilization.Exempt)

	got, _ = get(userDefault, "workloadKind="+common.SandboxKind)
	assert.Empty(t, got.Matched)
	assert.Empty(t, got.LowUtilization.AllOf)

	_, code = get(userDefault, "workloadKind=Nope")
	assert.Equal(t, http.StatusBadRequest, code)
	_, code = get(userDefault, "workloadKind="+common.PytorchJobKind+"&user="+userOther)
	assert.Equal(t, http.StatusForbidden, code)
	_, code = get(userSelfRead, "workloadKind="+common.PytorchJobKind)
	assert.Equal(t, http.StatusForbidden, code)

	got, code = get(userAdmin, "workloadKind="+common.PytorchJobKind+"&user="+userOther)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, userOther, got.User)

	u := &v1.User{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userOther}, u))
	commonuser.AssignImportantWorkspace(u, "ws1")
	require.NoError(t, f.cli.Update(t.Context(), u))
	got, _ = get(userOther, "workloadKind="+common.PytorchJobKind)
	assert.Nil(t, got.LowUtilization.Exempt, "an important user is exempt only by a personal policy")
	commonuser.AssignManagedWorkspace(u, "ws1")
	require.NoError(t, f.cli.Update(t.Context(), u))
	got, _ = get(userOther, "workloadKind="+common.PytorchJobKind)
	assert.Equal(t, &view.LowUtilExempt{User: true, Reason: "manager"}, got.LowUtilization.Exempt)
}

func TestGetPolicyAsMember(t *testing.T) {
	f := policyFixture(t)
	c := f.ctx(userDefault, "lt", "")
	_, err := f.h.getPolicy(c)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)

	c = f.ctx(userDefault, "lt", "")
	c.Request.URL.RawQuery = "workspace=ws1"
	res, err := f.h.getPolicy(c)
	require.NoError(t, err)
	assert.Equal(t, "lt", res.(view.PolicyResponse).Name)
}

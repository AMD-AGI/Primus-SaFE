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

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apimetrics "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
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

	rsp := qosCall(t, f.h, userDefault, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())

	rsp = qosCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var created view.PolicyResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &created))
	assert.NotEmpty(t, created.ResourceVersion)

	// Writing again needs the version that was read.
	rsp = qosCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	body.ResourceVersion = "999"
	rsp = qosCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	body.ResourceVersion = created.ResourceVersion
	body.Rules.LowUtilization = trainLowUtil(20)
	rsp = qosCall(t, f.h, userAdmin, "p1", http.MethodPut, body, f.h.PutPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	stored := &v1.Policy{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: "p1"}, stored))
	assert.Equal(t, 20, stored.Spec.Rules.LowUtilization.Rules[0].Threshold)

	rsp = qosCall(t, f.h, userAdmin, "Bad_Name", http.MethodPut, body, f.h.PutPolicy)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())

	rsp = qosCall(t, f.h, userReadonly, "", http.MethodGet, nil, f.h.ListPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var listed view.ListPolicyResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &listed))
	assert.Len(t, listed.Items, 1)

	rsp = qosCall(t, f.h, userAdmin, "p1", http.MethodDelete, nil, f.h.DeletePolicy)
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(f.cli.Get(t.Context(), client.ObjectKey{Name: "p1"}, stored)))
}

func TestPolicyConfigPutAndBindings(t *testing.T) {
	f := newAccessFixture(t)
	body := view.PutPolicyConfigRequest{
		Target: v1.PolicyTarget{Kind: v1.PolicyTargetCluster, Name: "c1"},
		AllOf:  &v1.PolicyBindings{Default: []string{"p1"}},
	}
	rsp := qosCall(t, f.h, userAdmin, "c1", http.MethodPut, body, f.h.PutPolicyConfig)
	assert.Equal(t, http.StatusBadRequest, rsp.Code, rsp.Body.String())
	rsp = qosCall(t, f.h, userAdmin, "cluster-c1", http.MethodPut, body, f.h.PutPolicyConfig)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	bind := view.PolicyBindingRequest{Set: "oneOf", Level: "default", Policy: "p2"}
	rsp = qosCall(t, f.h, userAdmin, "cluster-c1", http.MethodPost, bind, f.h.BindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	unbind := view.PolicyBindingRequest{Set: "allOf", Level: "default", Policy: "p1"}
	rsp = qosCall(t, f.h, userAdmin, "cluster-c1", http.MethodDelete, unbind, f.h.UnbindPolicy)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	stored := &v1.PolicyConfig{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: "cluster-c1"}, stored))
	assert.Nil(t, stored.Spec.AllOf)
	assert.Equal(t, []string{"p2"}, stored.Spec.OneOf.Default)

	rsp = qosCall(t, f.h, userAdmin, "", http.MethodGet, nil, f.h.ListPolicyConfig)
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
	assert.Equal(t, &view.LowUtilExempt{User: true, Reason: "important"}, got.LowUtilization.Exempt)
}

func TestEffectivePolicyQuota(t *testing.T) {
	commonconfig.SetValue("auth.mode", "external")
	commonconfig.SetValue("auth.scim.enabled", "true")
	defer commonconfig.UnsetValue("auth.mode")
	defer commonconfig.UnsetValue("auth.scim.enabled")
	f := policyFixture(t)
	ctx := t.Context()
	get := func() *view.EffectivePolicyResponse {
		c := f.ctx(userDefault, "ws1", "")
		c.Request.URL.RawQuery = "workloadKind=" + common.PytorchJobKind
		res, err := f.h.getEffectivePolicy(c)
		require.NoError(t, err)
		return res.(*view.EffectivePolicyResponse)
	}
	got := get()
	assert.Equal(t, []string{}, got.Teams)
	assert.Nil(t, got.Quota)

	u := &v1.User{}
	require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: userDefault}, u))
	v1.SetAnnotation(u, v1.ScimTeamsAnnotation, `["team-a"]`)
	require.NoError(t, f.cli.Update(ctx, u))
	require.NoError(t, f.cli.Create(ctx, &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "gpu-16"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "16"}}}}))
	require.NoError(t, f.cli.Create(ctx, &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "team-64"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "64"}}}}))
	cfg := &v1.PolicyConfig{}
	require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: "cluster-c1"}, cfg))
	cfg.Spec.AllOf = &v1.PolicyBindings{Default: []string{"lt", "gpu-16"},
		Teams: map[string][]string{"team-a": {"team-64"}}}
	require.NoError(t, f.cli.Update(ctx, cfg))

	got = get()
	assert.Equal(t, []string{"team-a"}, got.Teams)
	assert.Contains(t, got.Matched, view.MatchedPolicy{Policy: "team-64", Set: "allOf", Level: "team:team-a"})
	assert.Equal(t, &view.EffectiveQuota{Source: view.QuotaFromPolicy,
		Users: []view.QuotaValue{{Policy: "gpu-16", Level: "default", Value: v1.ResourceCap{GPU: "16"}}},
		Teams: []view.QuotaValue{{Policy: "team-64", Level: "team:team-a", Team: "team-a", Value: v1.ResourceCap{GPU: "64"}}},
		OneOf: []view.QuotaValue{},
	}, got.Quota)

	// The workspace's Qos decides until its config is marked for phase b.
	require.NoError(t, f.cli.Create(ctx, &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}}}))
	got = get()
	assert.Equal(t, &view.EffectiveQuota{Source: view.QuotaFromQos,
		Users: []view.QuotaValue{{Value: v1.ResourceCap{GPU: "8"}}}, Teams: []view.QuotaValue{}, OneOf: []view.QuotaValue{},
	}, got.Quota)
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

func TestTranscribeWorkspacePolicy(t *testing.T) {
	f := policyFixture(t)
	ctx := t.Context()
	user := func(name string) *v1.User {
		u := &v1.User{}
		require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: name}, u))
		return u
	}
	ws := func() *v1.Workspace {
		w := &v1.Workspace{}
		require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: "ws1"}, w))
		return w
	}
	train := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{
		v1.TrainScope: {Threshold: 5, Window: "1h", Mode: v1.LowUtilizationAverage}}
	transcribe := func(u *v1.User, req *view.PatchWorkspaceRequest) error {
		changes, err := f.h.planWorkspacePolicy(ctx, ws(), u, req)
		if err != nil || len(changes) == 0 {
			return err
		}
		return f.h.applyScopeChanges(ctx, "ws1", changes)
	}

	// Without a config of its own, the legacy fields are written as before, by an administrator.
	req := &view.PatchWorkspaceRequest{LowUtilization: &train}
	err := transcribe(user(userDefault), req)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
	require.NoError(t, transcribe(user(userAdmin), req))
	assert.NotNil(t, req.LowUtilization)

	// Sending back what applies changes nothing and needs nobody special.
	w := ws()
	w.Spec.LowUtilization = train
	require.NoError(t, f.cli.Update(ctx, w))
	req = &view.PatchWorkspaceRequest{LowUtilization: &train}
	require.NoError(t, transcribe(user(userDefault), req))
	assert.Nil(t, req.LowUtilization)

	// With a config of its own, the change goes into a policy for the scope.
	policies, _ := migrate.PhaseA(ws())
	names := []string{}
	for _, p := range policies {
		require.NoError(t, f.cli.Create(ctx, p))
		names = append(names, p.Name)
	}
	require.NoError(t, f.cli.Create(ctx, migrate.NewWorkspaceConfig(ws(), names)))
	same := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{
		v1.TrainScope: {Mode: v1.LowUtilizationAverage, Rules: []v1.LowUtilizationRule{{Threshold: 5, Window: "1h"}}}}
	req = &view.PatchWorkspaceRequest{LowUtilization: &same}
	require.NoError(t, transcribe(user(userDefault), req))
	assert.Nil(t, req.LowUtilization)

	changed := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{
		v1.TrainScope: {Threshold: 8, Window: "2h", Mode: v1.LowUtilizationAverage},
		v1.InferScope: {Threshold: 3, Window: "1h", Mode: v1.LowUtilizationMin}}
	idle := map[v1.WorkspaceScope]string{v1.SandboxScope: "4h", v1.TrainScope: "1h", v1.InferScope: "1h"}
	req = &view.PatchWorkspaceRequest{LowUtilization: &changed, IdleTime: &idle}
	err = transcribe(user(userDefault), req)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)

	// Planning writes nothing; the changes are written after the rest of the patch is saved.
	req = &view.PatchWorkspaceRequest{LowUtilization: &changed, IdleTime: &idle}
	planned, err := f.h.planWorkspacePolicy(ctx, ws(), user(userAdmin), req)
	require.NoError(t, err)
	assert.Len(t, planned, 4)
	assert.Nil(t, req.LowUtilization)
	assert.Nil(t, req.IdleTime)
	assert.True(t, apierrors.IsNotFound(f.cli.Get(ctx, client.ObjectKey{Name: "ws1-idletime-sandbox"}, &v1.Policy{})))
	require.NoError(t, f.h.applyScopeChanges(ctx, "ws1", planned))

	e, err := commonpolicy.Load(ctx, f.cli, "ws1")
	require.NoError(t, err)
	assert.Equal(t, []string{"ws1-lowutilization-infer", "ws1-lowutilization-train", "ws1-idletime-sandbox",
		"ws1-idletime-train"}, e.Config.Spec.AllOf.Default)
	lowUtil, idleNow, conflicts := migrate.LegacyPhaseA(e)
	assert.Empty(t, conflicts)
	assert.Equal(t, []v1.LowUtilizationRule{{Threshold: 8, Window: "2h"}}, lowUtil[v1.TrainScope].Rules)
	assert.Equal(t, v1.LowUtilizationMin, lowUtil[v1.InferScope].Mode)
	// Infer has no kind idle time applies to; Train's holds for PyTorchJobs.
	assert.Equal(t, map[v1.WorkspaceScope]string{v1.SandboxScope: "4h", v1.TrainScope: "1h"}, idleNow)
	assert.Equal(t, []string{common.PytorchJobKind}, e.Policies["ws1-idletime-train"].Spec.WorkloadKinds)

	// A scope policy another config also binds is not changed under it.
	other := &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws2"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws2"},
			AllOf: &v1.PolicyBindings{Default: []string{"ws1-idletime-sandbox"}}}}
	require.NoError(t, f.cli.Create(ctx, other))
	shared := map[v1.WorkspaceScope]string{v1.SandboxScope: "5h", v1.TrainScope: "1h"}
	err = transcribe(user(userAdmin), &view.PatchWorkspaceRequest{IdleTime: &shared})
	assert.True(t, apierrors.IsConflict(err), "%v", err)
	require.NoError(t, f.cli.Delete(ctx, other))
	// The migrated policy for Train is no longer bound and is gone.
	assert.True(t, apierrors.IsNotFound(f.cli.Get(ctx, client.ObjectKey{Name: names[0]}, &v1.Policy{})))

	// A scope that another policy also sets cannot be written per scope.
	wide := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "wide"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{LowUtilization: trainLowUtil(1)}}}
	require.NoError(t, f.cli.Create(ctx, wide))
	cfg := e.Config.DeepCopy()
	migrate.AttachDefault(cfg, "wide")
	require.NoError(t, f.cli.Update(ctx, cfg))
	back := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{v1.TrainScope: train[v1.TrainScope]}
	req = &view.PatchWorkspaceRequest{LowUtilization: &back}
	refused := testutil.ToFloat64(apimetrics.WorkspacePolicyConflictsTotal)
	err = transcribe(user(userAdmin), req)
	assert.True(t, apierrors.IsConflict(err), "%v", err)
	assert.Equal(t, refused+1, testutil.ToFloat64(apimetrics.WorkspacePolicyConflictsTotal))
}

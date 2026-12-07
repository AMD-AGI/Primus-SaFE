/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	jsonpatchv5 "github.com/evanphx/json-patch/v5"
	jsonpatch "gomodules.xyz/jsonpatch/v2"
	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func policyWorkspace() *v1.Workspace {
	return &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: "ws", UID: types.UID("uid-ws")},
		Spec: v1.WorkspaceSpec{
			Cluster: "c1",
			LowUtilization: map[v1.WorkspaceScope]v1.LowUtilizationPolicy{
				v1.TrainScope: {Threshold: 5, Window: "1h", Mode: v1.LowUtilizationAverage},
			},
			IdleTime: map[v1.WorkspaceScope]string{v1.SandboxScope: "2h"},
		},
	}
}

func idlePolicy(name, idle string) *v1.WorkloadPolicy {
	return &v1.WorkloadPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.WorkloadPolicySpec{WorkloadKinds: []string{common.SandboxKind}, Rules: v1.PolicyRules{IdleTime: idle}},
	}
}

func policyConfig(kind v1.WorkloadPolicyTargetKind, name string, allOf, oneOf *v1.PolicyBindings) *v1.WorkloadPolicyConfig {
	return &v1.WorkloadPolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1.WorkloadPolicyConfigName(kind, name)},
		Spec: v1.WorkloadPolicyConfigSpec{
			Target: v1.WorkloadPolicyTarget{Kind: kind, Name: name},
			AllOf:  allOf,
			OneOf:  oneOf,
		},
	}
}

func applyConfigPatches(t *testing.T, obj *v1.WorkloadPolicyConfig, patches []jsonpatch.JsonPatchOperation) *v1.WorkloadPolicyConfig {
	t.Helper()
	raw, err := json.Marshal(obj)
	assert.NilError(t, err)
	ops, err := json.Marshal(patches)
	assert.NilError(t, err)
	patch, err := jsonpatchv5.DecodePatch(ops)
	assert.NilError(t, err)
	raw, err = patch.Apply(raw)
	assert.NilError(t, err)
	out := &v1.WorkloadPolicyConfig{}
	assert.NilError(t, json.Unmarshal(raw, out))
	return out
}

func TestWorkloadPolicyConfigMutatorWorkspace(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).WithObjects(policyWorkspace()).Build()
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	m := &WorkloadPolicyConfigMutator{Client: c, decoder: newDecoder(t), now: func() time.Time { return now }}

	cfg := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, cfg, nil))
	assert.Assert(t, resp.Allowed)
	assert.Equal(t, len(resp.Warnings), 1)
	assert.Assert(t, strings.Contains(resp.Warnings[0], "fields of workspace ws no longer apply"))
	got := applyConfigPatches(t, cfg, resp.Patches)
	assert.Equal(t, v1.GetAnnotation(got, v1.WorkloadPolicyMigratedAtAnnotation), "a:2026-12-15T08:00:00Z")
	assert.Equal(t, v1.GetLabel(got, v1.WorkspaceIdLabel), "ws")
	assert.Equal(t, v1.GetLabel(got, v1.ClusterIdLabel), "c1")
	assert.Equal(t, len(got.OwnerReferences), 1)
	assert.Equal(t, got.OwnerReferences[0].Kind, v1.WorkspaceKind)
	assert.DeepEqual(t, got.Spec.AllOf.Default, []string{"idle"})

	// An update that drops the mark gets it back, without a warning.
	edited := got.DeepCopy()
	delete(edited.Annotations, v1.WorkloadPolicyMigratedAtAnnotation)
	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Update, edited, got))
	assert.Assert(t, resp.Allowed)
	assert.Equal(t, len(resp.Warnings), 0)
	again := applyConfigPatches(t, edited, resp.Patches)
	assert.Equal(t, v1.GetAnnotation(again, v1.WorkloadPolicyMigratedAtAnnotation), "a:2026-12-15T08:00:00Z")
}

func TestWorkloadPolicyConfigMutatorClusterTarget(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", UID: types.UID("uid-c1")}}
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).WithObjects(cluster).Build()
	m := &WorkloadPolicyConfigMutator{Client: c, decoder: newDecoder(t), now: time.Now}
	cfg := policyConfig(v1.WorkloadPolicyTargetCluster, "c1", nil, nil)
	warnings, err := m.mutate(context.Background(), cfg, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(warnings), 0)
	assert.Equal(t, v1.GetLabel(cfg, v1.ClusterIdLabel), "c1")
	assert.Equal(t, cfg.OwnerReferences[0].Kind, v1.ClusterKind)
	assert.Equal(t, v1.GetAnnotation(cfg, v1.WorkloadPolicyMigratedAtAnnotation), "", "a cluster has no legacy fields")

	// A missing target is left to the validator.
	missing := policyConfig(v1.WorkloadPolicyTargetWorkspace, "gone", nil, nil)
	_, err = m.mutate(context.Background(), missing, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(missing.OwnerReferences), 0)
}

func TestWorkloadPolicyConfigValidator(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).
		WithObjects(policyWorkspace(), idlePolicy("idle", "1h")).Build()
	v := &WorkloadPolicyConfigValidator{Client: c, decoder: newDecoder(t)}

	ok := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, ok, nil))
	assert.Assert(t, resp.Allowed, resp.Result)

	missing := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"nope"}}, nil)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, missing, ok))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "WorkloadPolicy nope does not exist"))

	noTarget := policyConfig(v1.WorkloadPolicyTargetCluster, "c9", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, noTarget, nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "spec.target: Cluster c9 does not exist"))
}

func TestWorkloadPolicyValidator(t *testing.T) {
	bound := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"idle"}}, &v1.PolicyBindings{Default: []string{"idle"}})
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).
		WithObjects(idlePolicy("idle", "1h"), idlePolicy("free", "1h"), bound).Build()
	v := &WorkloadPolicyValidator{Client: c, decoder: newDecoder(t)}

	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, idlePolicy("new", "2h"), nil))
	assert.Assert(t, resp.Allowed, resp.Result)

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, idlePolicy("bad", "30s"), nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "spec.rules.idleTime: must be at least 1m0s"))

	changed := idlePolicy("idle", "1h")
	changed.Spec.Rules.LowUtilization = &v1.LowUtilizationPolicy{Disabled: true}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, changed, idlePolicy("idle", "1h")))
	assert.Assert(t, resp.Allowed, resp.Result)

	// An update may not add a rule that is not allowed where a config binds the policy.
	saved := workloadPolicyOptions
	workloadPolicyOptions.PhaseB = true
	defer func() { workloadPolicyOptions = saved }()
	team := &v1.WorkloadPolicy{ObjectMeta: metav1.ObjectMeta{Name: "idle"},
		Spec: v1.WorkloadPolicySpec{Rules: v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "8"}}}}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, team, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message,
		"WorkloadPolicyConfig workspace-ws allOf.default: WorkloadPolicy idle sets teamMaxResources"))
	workloadPolicyOptions = saved

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Equal(t, resp.Result.Code, int32(http.StatusConflict))
	assert.Assert(t, strings.Contains(resp.Result.Message, "bound by WorkloadPolicyConfig workspace-ws"))

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("free", "1h")))
	assert.Assert(t, resp.Allowed, resp.Result)
}

func TestWorkloadPolicyWebhooksReadLive(t *testing.T) {
	scheme := newSchemeForWebhookTests(t)
	bound := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	deleting := idlePolicy("going", "1h")
	deleting.Finalizers = []string{"test/hold"}
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	// The cache has not seen the binding or the new policies yet.
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policyWorkspace()).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policyWorkspace(), idlePolicy("idle", "1h"), deleting, bound).Build()

	pv := &WorkloadPolicyValidator{Client: cache, apiReader: live, decoder: newDecoder(t)}
	resp := pv.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "bound by WorkloadPolicyConfig workspace-ws"))

	cv := &WorkloadPolicyConfigValidator{Client: cache, apiReader: live, decoder: newDecoder(t)}
	resp = cv.Handle(context.Background(), newRequest(t, admissionv1.Create, bound, nil))
	assert.Assert(t, resp.Allowed, resp.Result)

	binding := policyConfig(v1.WorkloadPolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle", "going"}}, nil)
	resp = cv.Handle(context.Background(), newRequest(t, admissionv1.Update, binding, bound))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "WorkloadPolicy going is being deleted and cannot be bound"))
}

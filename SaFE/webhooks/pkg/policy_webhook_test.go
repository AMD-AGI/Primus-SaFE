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

func idlePolicy(name, idle string) *v1.Policy {
	return &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.PolicySpec{WorkloadKinds: []string{common.SandboxKind}, Rules: v1.PolicyRules{IdleTime: idle}},
	}
}

func policyConfig(kind v1.PolicyTargetKind, name string, allOf, oneOf *v1.PolicyBindings) *v1.PolicyConfig {
	return &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(kind, name)},
		Spec: v1.PolicyConfigSpec{
			Target: v1.PolicyTarget{Kind: kind, Name: name},
			AllOf:  allOf,
			OneOf:  oneOf,
		},
	}
}

func applyConfigPatches(t *testing.T, obj *v1.PolicyConfig, patches []jsonpatch.JsonPatchOperation) *v1.PolicyConfig {
	t.Helper()
	raw, err := json.Marshal(obj)
	assert.NilError(t, err)
	ops, err := json.Marshal(patches)
	assert.NilError(t, err)
	patch, err := jsonpatchv5.DecodePatch(ops)
	assert.NilError(t, err)
	raw, err = patch.Apply(raw)
	assert.NilError(t, err)
	out := &v1.PolicyConfig{}
	assert.NilError(t, json.Unmarshal(raw, out))
	return out
}

func TestPolicyConfigMutatorWorkspace(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).WithObjects(policyWorkspace()).Build()
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	m := &PolicyConfigMutator{Client: c, decoder: newDecoder(t), now: func() time.Time { return now }}

	cfg := policyConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp := m.Handle(context.Background(), newRequest(t, admissionv1.Create, cfg, nil))
	assert.Assert(t, resp.Allowed)
	assert.Equal(t, len(resp.Warnings), 1)
	assert.Assert(t, strings.Contains(resp.Warnings[0], "fields of workspace ws no longer apply"))
	got := applyConfigPatches(t, cfg, resp.Patches)
	assert.Equal(t, v1.GetAnnotation(got, v1.PolicyMigratedAtAnnotation), "a:2026-12-15T08:00:00Z")
	assert.Equal(t, v1.GetLabel(got, v1.WorkspaceIdLabel), "ws")
	assert.Equal(t, v1.GetLabel(got, v1.ClusterIdLabel), "c1")
	assert.Equal(t, len(got.OwnerReferences), 1)
	assert.Equal(t, got.OwnerReferences[0].Kind, v1.WorkspaceKind)
	assert.DeepEqual(t, got.Spec.AllOf.Default, []string{"idle"})

	// An update that drops the mark gets it back, without a warning.
	edited := got.DeepCopy()
	delete(edited.Annotations, v1.PolicyMigratedAtAnnotation)
	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Update, edited, got))
	assert.Assert(t, resp.Allowed)
	assert.Equal(t, len(resp.Warnings), 0)
	again := applyConfigPatches(t, edited, resp.Patches)
	assert.Equal(t, v1.GetAnnotation(again, v1.PolicyMigratedAtAnnotation), "a:2026-12-15T08:00:00Z")

	// So does the mark that the config holds the timeout ceilings.
	v1.SetAnnotation(again, v1.PolicyRuntimeMigratedAtAnnotation, "2026-12-28T08:00:00Z")
	edited = again.DeepCopy()
	delete(edited.Annotations, v1.PolicyRuntimeMigratedAtAnnotation)
	resp = m.Handle(context.Background(), newRequest(t, admissionv1.Update, edited, again))
	assert.Assert(t, resp.Allowed)
	again = applyConfigPatches(t, edited, resp.Patches)
	assert.Equal(t, v1.GetAnnotation(again, v1.PolicyRuntimeMigratedAtAnnotation), "2026-12-28T08:00:00Z")
}

func TestPolicyConfigMutatorClusterTarget(t *testing.T) {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", UID: types.UID("uid-c1")}}
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).WithObjects(cluster).Build()
	m := &PolicyConfigMutator{Client: c, decoder: newDecoder(t), now: time.Now}
	cfg := policyConfig(v1.PolicyTargetCluster, "c1", nil, nil)
	warnings, err := m.mutate(context.Background(), cfg, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(warnings), 0)
	assert.Equal(t, v1.GetLabel(cfg, v1.ClusterIdLabel), "c1")
	assert.Equal(t, cfg.OwnerReferences[0].Kind, v1.ClusterKind)
	assert.Equal(t, v1.GetAnnotation(cfg, v1.PolicyMigratedAtAnnotation), "", "a cluster has no legacy fields")

	// A missing target is left to the validator.
	missing := policyConfig(v1.PolicyTargetWorkspace, "gone", nil, nil)
	_, err = m.mutate(context.Background(), missing, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(missing.OwnerReferences), 0)
}

func TestPolicyConfigValidator(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).
		WithObjects(policyWorkspace(), idlePolicy("idle", "1h")).Build()
	v := &PolicyConfigValidator{Client: c, decoder: newDecoder(t)}

	ok := policyConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, ok, nil))
	assert.Assert(t, resp.Allowed, resp.Result)

	missing := policyConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"nope"}}, nil)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, missing, ok))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "Policy nope does not exist"))

	noTarget := policyConfig(v1.PolicyTargetCluster, "c9", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, noTarget, nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "spec.target: Cluster c9 does not exist"))
}

// A part-minute window, such as one the migration carries over from a workspace in a create, is
// allowed with a warning; a delete gets none.
func TestPolicyValidatorWarnsOfAPartMinuteWindow(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).Build()
	v := &PolicyValidator{Client: c, decoder: newDecoder(t)}
	lowUtil := func(window string) *v1.Policy {
		return &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "idle-gpus"}, Spec: v1.PolicySpec{
			WorkloadKinds: []string{common.PytorchJobKind}, Rules: v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
				Mode: v1.LowUtilizationAverage, Rules: []v1.LowUtilizationRule{{Threshold: 5, Window: window}}}}}}
	}
	part := lowUtil("5m30s")

	for _, op := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
		resp := v.Handle(context.Background(), newRequest(t, op, part, lowUtil("30m")))
		assert.Assert(t, resp.Allowed, resp.Result)
		assert.Assert(t, len(resp.Warnings) == 1 && strings.Contains(resp.Warnings[0], "spec.rules.lowUtilization: window 5m30s is not whole minutes"),
			"%s: warnings %q", op, resp.Warnings)
	}
	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, lowUtil("30m"), nil))
	assert.Assert(t, resp.Allowed && len(resp.Warnings) == 0, "%v %q", resp.Result, resp.Warnings)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, part))
	assert.Assert(t, resp.Allowed && len(resp.Warnings) == 0, "%v %q", resp.Result, resp.Warnings)
}

func TestPolicyValidator(t *testing.T) {
	bound := policyConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"idle"}}, &v1.PolicyBindings{Default: []string{"idle"}})
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).
		WithObjects(idlePolicy("idle", "1h"), idlePolicy("free", "1h"), bound).Build()
	v := &PolicyValidator{Client: c, decoder: newDecoder(t)}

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
	saved := policyOptions
	policyOptions.PhaseB = true
	defer func() { policyOptions = saved }()
	team := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "idle"},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "8"}}}}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, team, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message,
		"PolicyConfig workspace-ws allOf.default: Policy idle sets teamMaxResources"))
	policyOptions = saved

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Equal(t, resp.Result.Code, int32(http.StatusConflict))
	assert.Assert(t, strings.Contains(resp.Result.Message, "bound by PolicyConfig workspace-ws"))

	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("free", "1h")))
	assert.Assert(t, resp.Allowed, resp.Result)
}

func TestPolicyWebhooksReadLive(t *testing.T) {
	scheme := newSchemeForWebhookTests(t)
	bound := policyConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle"}}, nil)
	deleting := idlePolicy("going", "1h")
	deleting.Finalizers = []string{"test/hold"}
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	// The cache has not seen the binding or the new policies yet.
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policyWorkspace()).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(policyWorkspace(), idlePolicy("idle", "1h"), deleting, bound).Build()

	pv := &PolicyValidator{Client: cache, apiReader: live, decoder: newDecoder(t)}
	resp := pv.Handle(context.Background(), newRequest(t, admissionv1.Delete, nil, idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "bound by PolicyConfig workspace-ws"))

	cv := &PolicyConfigValidator{Client: cache, apiReader: live, decoder: newDecoder(t)}
	resp = cv.Handle(context.Background(), newRequest(t, admissionv1.Create, bound, nil))
	assert.Assert(t, resp.Allowed, resp.Result)

	binding := policyConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"idle", "going"}}, nil)
	resp = cv.Handle(context.Background(), newRequest(t, admissionv1.Update, binding, bound))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "Policy going is being deleted and cannot be bound"))
}

func idleTier(name, tier, cluster string) *v1.Policy {
	p := idlePolicy(name, "1h")
	p.Spec.Tier = &v1.PolicyTier{Name: tier}
	if cluster != "" {
		p.Labels = map[string]string{v1.PolicyTierClusterLabel: cluster}
	}
	return p
}

// A tier name is unique among the tiers offered in a cluster, a position binds at most one tier, the labels
// follow the spec, and only the platform writes a personal policy.
func TestPolicyValidatorTiers(t *testing.T) {
	bound := policyConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"basic", "idle"}}, &v1.PolicyBindings{Default: []string{"idle"}})
	c := fake.NewClientBuilder().WithScheme(newSchemeForWebhookTests(t)).
		WithObjects(idleTier("basic", "Basic", "c1"), idlePolicy("idle", "1h"), bound).Build()
	v := &PolicyValidator{Client: c, decoder: newDecoder(t)}

	resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, idleTier("basic-c2", "Basic", "c2"), nil))
	assert.Assert(t, resp.Allowed, resp.Result)
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, idleTier("basic-all", "Basic", ""), nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "spec.tier.name: Basic is already the name of tier basic"))
	runtime := 7200
	component := idleTier("basic-rt", "Basic", "c1")
	component.Spec.Rules = v1.PolicyRules{MaxRuntime: &runtime}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, component, nil))
	assert.Assert(t, resp.Allowed, "a component of the tier that sets another rule: %v", resp.Result)

	// idle is bound at oneOf.default and next to the tier basic, so it cannot become a tier.
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Update, idleTier("idle", "Other", ""), idlePolicy("idle", "1h")))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "Policy idle is a tier, which may only be bound at allOf.default, allOf.teams or oneOf.users"))
	assert.Assert(t, strings.Contains(resp.Result.Message, "binds more than one tier (basic, idle)"))

	mislabeled := idleTier("new", "New", "")
	mislabeled.Labels = map[string]string{v1.PolicyTypeLabel: v1.PolicyTypePrivilege}
	resp = v.Handle(context.Background(), newRequest(t, admissionv1.Create, mislabeled, nil))
	assert.Assert(t, !resp.Allowed)
	assert.Assert(t, strings.Contains(resp.Result.Message, "does not match the spec"))

	personal := idlePolicy("ws-alice", "1h")
	personal.Spec.Tier = &v1.PolicyTier{Name: "Basic", Personal: true}
	req := newRequest(t, admissionv1.Create, personal, nil)
	req.UserInfo.Username = "kubernetes-admin"
	resp = v.Handle(context.Background(), req)
	assert.Assert(t, !resp.Allowed)
	assert.Equal(t, resp.Result.Code, int32(http.StatusForbidden))
	req.UserInfo.Username = "system:serviceaccount:primus-safe:primus-safe"
	resp = v.Handle(context.Background(), req)
	assert.Assert(t, resp.Allowed, resp.Result)

	req = newRequest(t, admissionv1.Update, idlePolicy("ws-alice", "1h"), personal)
	req.UserInfo.Username = "kubernetes-admin"
	resp = v.Handle(context.Background(), req)
	assert.Equal(t, resp.Result.Code, int32(http.StatusForbidden), "a personal policy may not be made an ordinary one")
}

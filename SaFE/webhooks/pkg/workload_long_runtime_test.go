/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

const (
	longRuntimeCreator    = "sandbox-controller"
	longRuntimeAnnotation = "agents.example/assertion"
	sandboxCeiling        = 10800
)

// longRuntimeEnv is a validator with sandbox admission on, a Sandbox runtime ceiling of 3h in ws-1,
// and a workspace review that allows use and any verb set in grants.
type longRuntimeEnv struct {
	validator *WorkloadValidator
	grants    map[string]bool
	verbs     *[]string
	request   admission.Request
	workload  *v1.Workload
}

func newLongRuntimeEnv(t *testing.T) *longRuntimeEnv {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cfg, wl, token := admissionFixture(t, key, "k1")
	jwks, err := json.Marshal(keySet(key, "k1"))
	require.NoError(t, err)
	for k, v := range map[string]any{
		"enabled": true, "creator": longRuntimeCreator, "annotation": longRuntimeAnnotation, "jwks": string(jwks),
		"issuer": cfg.Issuer, "audience": cfg.Audience, "token_type": cfg.TokenType, "algorithm": cfg.Algorithm,
		"actor": cfg.Actor, "detail_type": cfg.DetailType,
	} {
		viper.Set("sandbox.admission."+k, v)
	}
	v1.SetAnnotation(wl, longRuntimeAnnotation, token)

	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, authorizationv1.AddToScheme(scheme))
	grants := map[string]bool{}
	var verbs []string
	cli := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws-1"},
			Spec: v1.QosSpec{MaxRuntime: map[string]int{string(v1.SandboxScope): sandboxCeiling}}},
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-1"}},
	).Build(), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			verb := review.Spec.ResourceAttributes.Verb
			verbs = append(verbs, verb)
			review.Status.Allowed = verb == workspaceUseVerb || grants[verb]
			return nil
		},
	})
	req := admission.Request{}
	req.UserInfo.Username = longRuntimeCreator
	return &longRuntimeEnv{
		validator: &WorkloadValidator{Client: cli}, grants: grants, verbs: &verbs, request: req, workload: wl,
	}
}

// update validates a timeout change of the sandbox workload from oldTimeout to newTimeout.
func (e *longRuntimeEnv) update(oldTimeout, newTimeout *int) error {
	oldWorkload, newWorkload := e.workload.DeepCopy(), e.workload.DeepCopy()
	oldWorkload.Spec.Timeout, newWorkload.Spec.Timeout = oldTimeout, newTimeout
	return e.validator.validateSandboxIdentity(context.Background(), e.request, newWorkload, oldWorkload)
}

// A sandbox creator that raises the timeout above the qos ceiling needs the long-runtime grant of the
// asserted user in the workspace; a change that stays within the ceiling, or does not raise it, does not.
func TestSandboxCreatorTimeoutAboveCeilingNeedsLongRuntime(t *testing.T) {
	e := newLongRuntimeEnv(t)
	within, above, unlimited := pointer.Int(sandboxCeiling), pointer.Int(12*3600), (*int)(nil)

	err := e.update(within, above)
	require.ErrorContains(t, err, "long-runtime")
	require.ErrorContains(t, e.update(within, unlimited), "long-runtime")
	require.ErrorContains(t, e.update(within, pointer.Int(0)), "long-runtime")

	require.NoError(t, e.update(within, pointer.Int(3600)))
	require.NoError(t, e.update(above, above))
	require.NoError(t, e.update(unlimited, unlimited))
	require.NoError(t, e.update(unlimited, above))
	require.NoError(t, e.update(above, pointer.Int(6*3600)))

	e.grants[workspaceLongRuntimeVerb] = true
	require.NoError(t, e.update(within, above))
	require.NoError(t, e.update(within, unlimited))
}

// A sandbox creator that creates a workload with a timeout above the qos ceiling needs the long-runtime
// grant of the asserted user; one within the ceiling does not ask for it.
func TestSandboxCreatorCreateAboveCeilingNeedsLongRuntime(t *testing.T) {
	e := newLongRuntimeEnv(t)
	create := func(timeout *int) error {
		wl := e.workload.DeepCopy()
		wl.Spec.Timeout = timeout
		return e.validator.validateSandboxIdentity(context.Background(), e.request, wl, nil)
	}

	require.NoError(t, create(pointer.Int(sandboxCeiling)))
	require.NotContains(t, *e.verbs, "long-runtime")
	require.ErrorContains(t, create(pointer.Int(12*3600)), "long-runtime")

	e.grants[workspaceLongRuntimeVerb] = true
	require.NoError(t, create(pointer.Int(12*3600)))
}

// The create check of the qos ceiling is left to the sandbox admission for a request it has checked.
func TestValidateTimeoutSkipsCheckedSandboxCreate(t *testing.T) {
	e := newLongRuntimeEnv(t)
	wl := e.workload.DeepCopy()
	wl.Spec.Timeout = pointer.Int(12 * 3600)
	require.ErrorContains(t, e.validator.validateTimeout(context.Background(), wl), "exceeds the qos limit")
	checked := context.WithValue(context.Background(), sandboxRuntimeCheckedKey{}, true)
	require.NoError(t, e.validator.validateTimeout(checked, wl))
}

// Once the workspace's config holds the timeout ceilings, the sandbox creator is checked against the
// policy ceiling of the workload kind, not the qos value kept for rollback.
func TestSandboxCreatorTimeoutAbovePolicyCeilingNeedsLongRuntime(t *testing.T) {
	e := newLongRuntimeEnv(t)
	commonconfig.SetValue("workload.policy_max_runtime_enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("workload.policy_max_runtime_enable") })
	ceiling := func(seconds int) {
		ctx := context.Background()
		p := &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "sandbox-rt"},
			Spec: v1.PolicySpec{WorkloadKinds: []string{e.workload.SpecKind()}, Rules: v1.PolicyRules{MaxRuntime: &seconds}}}
		_ = e.validator.Delete(ctx, p)
		require.NoError(t, e.validator.Create(ctx, p))
	}
	require.NoError(t, e.validator.Create(context.Background(), &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws-1", Annotations: map[string]string{
			v1.PolicyRuntimeMigratedAtAnnotation: "2026-12-28T08:00:00Z",
		}},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws-1"},
			AllOf: &v1.PolicyBindings{Default: []string{"sandbox-rt"}}},
	}))

	// A policy ceiling below the qos value.
	ceiling(1800)
	require.ErrorContains(t, e.update(pointer.Int(1800), pointer.Int(3000)), "above the limit of 1800 seconds")
	// A policy ceiling above the qos value.
	ceiling(6 * 3600)
	require.NoError(t, e.update(pointer.Int(3600), pointer.Int(5*3600)))
	require.ErrorContains(t, e.update(pointer.Int(3600), pointer.Int(7*3600)), "long-runtime")
}

// A workload with no qos ceiling has no limit to exceed.
func TestSandboxCreatorTimeoutWithoutCeiling(t *testing.T) {
	e := newLongRuntimeEnv(t)
	require.NoError(t, e.validator.Delete(context.Background(), &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: "ws-1"}}))
	require.NoError(t, e.update(pointer.Int(3600), pointer.Int(12*3600)))
}

// The ceiling of a sandbox workload comes from spec.workspace, which is immutable and asserted, so a
// workspace label naming a workspace without a qos ceiling does not lift it.
func TestSandboxCreatorWorkspaceLabelDoesNotLiftCeiling(t *testing.T) {
	e := newLongRuntimeEnv(t)
	e.workload.Labels[v1.WorkspaceIdLabel] = "ws-other"
	require.ErrorContains(t, e.update(pointer.Int(3600), pointer.Int(12*3600)), "long-runtime")

	create := e.workload.DeepCopy()
	create.Spec.Timeout = pointer.Int(12 * 3600)
	require.ErrorContains(t, e.validator.validateSandboxIdentity(context.Background(), e.request, create, nil),
		"long-runtime")
}

// The authorization marks stand for checks the apiserver made, so the sandbox creator may not add or change
// them; a mark an update leaves as it is, or removes, stays allowed.
func TestSandboxCreatorMayNotSetAuthorizationMarks(t *testing.T) {
	e := newLongRuntimeEnv(t)
	for _, mark := range []string{
		v1.WorkloadRuntimeExtendedByAnnotation, v1.WorkloadHostPathAuthzAnnotation,
		v1.WorkloadPrivilegedVolumesAuthzAnnotation, v1.WorkloadCICDPrivilegedAuthzAnnotation,
		v1.WorkloadCICDDockerAnnotation, v1.WorkloadUserDirMountsOffAnnotation, v1.WorkloadLowUtilExemptAnnotation,
	} {
		marked := e.workload.DeepCopy()
		v1.SetAnnotation(marked, mark, "true")
		require.ErrorContains(t, e.validator.validateSandboxIdentity(context.Background(), e.request, marked, nil), mark)
		require.ErrorContains(t, e.validator.validateSandboxIdentity(context.Background(), e.request, marked, e.workload), mark)

		other := marked.DeepCopy()
		v1.SetAnnotation(other, mark, "other")
		require.ErrorContains(t, e.validator.validateSandboxIdentity(context.Background(), e.request, other, marked), mark)

		require.NoError(t, e.validator.validateSandboxIdentity(context.Background(), e.request, marked, marked))
		require.NoError(t, e.validator.validateSandboxIdentity(context.Background(), e.request, e.workload, marked))
	}
}

// High priority needs the high-priority grant of the asserted user, on create and when an update raises it.
func TestSandboxCreatorHighPriorityNeedsGrant(t *testing.T) {
	e := newLongRuntimeEnv(t)
	withPriority := func(priority int) *v1.Workload {
		wl := e.workload.DeepCopy()
		wl.Spec.Priority = priority
		wl.Spec.Timeout = pointer.Int(sandboxCeiling)
		return wl
	}
	validate := func(newPriority int, oldPriority *int) error {
		var old *v1.Workload
		if oldPriority != nil {
			old = withPriority(*oldPriority)
		}
		return e.validator.validateSandboxIdentity(context.Background(), e.request, withPriority(newPriority), old)
	}
	high, med := common.HighPriorityInt, common.MedPriorityInt

	require.NoError(t, validate(med, nil))
	require.NoError(t, validate(med, pointer.Int(high)))
	require.NoError(t, validate(high, pointer.Int(high)))
	require.NotContains(t, *e.verbs, workspaceHighPriorityVerb)
	require.ErrorContains(t, validate(high, nil), "high-priority")
	require.ErrorContains(t, validate(high, pointer.Int(med)), "high-priority")

	e.grants[workspaceHighPriorityVerb] = true
	require.NoError(t, validate(high, nil))
	require.NoError(t, validate(high, pointer.Int(med)))
}

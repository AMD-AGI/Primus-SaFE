/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"errors"
	"slices"
	"testing"

	"gotest.tools/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func dockerInPodWorkload(kind, workspace string) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "dip"},
		Spec: v1.WorkloadSpec{
			Workspace:        workspace,
			GroupVersionKind: v1.GroupVersionKind{Kind: kind, Version: "v1"},
		},
	}
	v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
	return w
}

func dockerInPodValidator(t *testing.T) *WorkloadValidator {
	t.Helper()
	native := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "native"}}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "external",
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	return &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(native, external).Build()}
}

// On a workspace with external capacity every kind may have Docker in Pod without a mark.
func TestValidateDockerInPodExternalWorkspace(t *testing.T) {
	v := dockerInPodValidator(t)
	for _, kind := range []string{common.PytorchJobKind, common.AuthoringKind, common.SandboxKind,
		common.DeploymentKind, common.CICDGithubRunnerKind} {
		assert.NilError(t, v.validateDockerInPod(context.Background(), dockerInPodWorkload(kind, "external")), kind)
	}
}

// Elsewhere the workload must carry the mark the apiserver sets for workload/privileged; a kind
// with a privileged template does not need it.
func TestValidateDockerInPodNativeWorkspace(t *testing.T) {
	v := dockerInPodValidator(t)
	for _, kind := range []string{common.PytorchJobKind, common.AuthoringKind, common.SandboxKind} {
		w := dockerInPodWorkload(kind, "native")
		err := v.validateDockerInPod(context.Background(), w)
		assert.Assert(t, apierrors.IsForbidden(err), "%s: %v", kind, err)
		assert.ErrorContains(t, err, "workload/privileged")

		v1.SetAnnotation(w, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
		assert.NilError(t, v.validateDockerInPod(context.Background(), w), kind)
	}
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind,
		common.CICDGithubRunnerKind, common.UnifiedJobKind} {
		assert.NilError(t, v.validateDockerInPod(context.Background(), dockerInPodWorkload(kind, "native")), kind)
	}
	// Off needs nothing.
	off := dockerInPodWorkload(common.PytorchJobKind, "native")
	v1.SetAnnotation(off, v1.WorkloadDockerInPodAnnotation, "false")
	assert.NilError(t, v.validateDockerInPod(context.Background(), off))
}

// A Sandbox with egress control cannot have Docker in Pod, on either kind of workspace.
func TestValidateDockerInPodRefusesSandboxWithEgressControl(t *testing.T) {
	v := dockerInPodValidator(t)
	for _, workspace := range []string{"native", "external"} {
		w := dockerInPodWorkload(common.SandboxKind, workspace)
		v1.SetAnnotation(w, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
		v1.SetAnnotation(w, v1.WorkloadEgressControlAnnotation, v1.TrueStr)
		err := v.validateDockerInPod(context.Background(), w)
		assert.ErrorContains(t, err, "egress control")

		// Without Docker in Pod the Sandbox passes.
		v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, "false")
		assert.NilError(t, v.validateDockerInPod(context.Background(), w))
	}
}

// Docker in Pod is part of the Pod spec and cannot change after creation.
func TestDockerInPodIsImmutable(t *testing.T) {
	v := &WorkloadValidator{}
	on := dockerInPodWorkload(common.PytorchJobKind, "native")
	off := dockerInPodWorkload(common.PytorchJobKind, "native")
	v1.SetAnnotation(off, v1.WorkloadDockerInPodAnnotation, "false")
	unset := dockerInPodWorkload(common.PytorchJobKind, "native")
	v1.RemoveAnnotation(unset, v1.WorkloadDockerInPodAnnotation)

	assert.ErrorContains(t, v.validateImmutableFields(on, off), v1.WorkloadDockerInPodAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(off, on), v1.WorkloadDockerInPodAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(on, unset), v1.WorkloadDockerInPodAnnotation)
	assert.NilError(t, v.validateImmutableFields(on, on.DeepCopy()))
	// A workload created before the annotation existed reads as off.
	assert.NilError(t, v.validateImmutableFields(off, unset))
}

// The mark for the Docker daemon records a grant checked on create, and what later changes to the
// workload are checked against; it cannot be added, removed or changed afterwards.
func TestDockerInPodAuthorizationMarkIsImmutable(t *testing.T) {
	v := &WorkloadValidator{}
	unmarked := dockerInPodWorkload(common.PytorchJobKind, "native")
	marked := dockerInPodWorkload(common.PytorchJobKind, "native")
	v1.SetAnnotation(marked, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
	changed := dockerInPodWorkload(common.PytorchJobKind, "native")
	v1.SetAnnotation(changed, v1.WorkloadDockerInPodAuthzAnnotation, "false")

	assert.ErrorContains(t, v.validateImmutableFields(unmarked, marked), v1.WorkloadDockerInPodAuthzAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(changed, marked), v1.WorkloadDockerInPodAuthzAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(marked, unmarked), v1.WorkloadDockerInPodAuthzAnnotation)
	assert.NilError(t, v.validateImmutableFields(marked, marked.DeepCopy()))
	assert.NilError(t, v.validateImmutableFields(unmarked, unmarked.DeepCopy()))
}

// A CI job takes Docker in Pod from its scale set, whatever it was created with. A scale set
// created before the annotation existed keeps Docker on for its jobs.
func TestWorkloadMutateCICDChildInheritsDockerInPod(t *testing.T) {
	for _, tt := range []struct {
		name, parent, child, want string
	}{
		{name: "scale set off", parent: "false", child: "", want: "false"},
		{name: "scale set on", parent: v1.TrueStr, child: "", want: v1.TrueStr},
		{name: "scale set off wins over the request", parent: "false", child: v1.TrueStr, want: "false"},
		{name: "scale set on wins over the request", parent: v1.TrueStr, child: "false", want: v1.TrueStr},
		{name: "scale set without the annotation", parent: "", child: "", want: v1.TrueStr},
	} {
		for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
			t.Run(tt.name+" "+kind, func(t *testing.T) {
				ws, parent, child := newEphemeralRunnerStorageFixture("")
				child.Spec.Kind = kind
				if tt.parent != "" {
					v1.SetAnnotation(parent, v1.WorkloadDockerInPodAnnotation, tt.parent)
				}
				if tt.child != "" {
					v1.SetAnnotation(child, v1.WorkloadDockerInPodAnnotation, tt.child)
				}
				m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
				assert.NilError(t, m.mutateOnCreation(context.Background(), child))
				assert.Equal(t, v1.GetAnnotation(child, v1.WorkloadDockerInPodAnnotation), tt.want)
			})
		}
	}
}

// A CI job whose scale set does not resolve keeps the value it was created with; one created
// without a value is refused, since there is nothing to take it from.
func TestWorkloadMutateCICDChildDockerInPodUnresolvedParent(t *testing.T) {
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		for _, own := range []string{"", "false", v1.TrueStr} {
			ws, parent, child := newEphemeralRunnerStorageFixture("")
			child.Spec.Kind = kind
			if own != "" {
				v1.SetAnnotation(child, v1.WorkloadDockerInPodAnnotation, own)
			}
			// The named scale set lives in another workspace, so it is not trusted.
			parent.Spec.Workspace = "ws2"
			m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
			err := m.mutateOnCreation(context.Background(), child)
			if own == "" {
				assert.ErrorContains(t, err, common.ScaleRunnerSetID, kind)
				continue
			}
			assert.NilError(t, err, kind)
			assert.Equal(t, v1.GetAnnotation(child, v1.WorkloadDockerInPodAnnotation), own, kind)
		}
	}
}

// A CI job imported from an adopted cluster without a value takes the value of its scale set when
// that resolves, and otherwise runs with what its kind runs with when it carries no value.
func TestWorkloadMutateAdoptedCICDChildDockerInPod(t *testing.T) {
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		for name, tc := range map[string]struct {
			mutate func(parent, child *v1.Workload)
			want   string
		}{
			"scale set of another workspace": {func(parent, _ *v1.Workload) { parent.Spec.Workspace = "ws2" }, v1.TrueStr},
			"no scale set named":             {func(_, child *v1.Workload) { child.Spec.Env = nil }, v1.TrueStr},
			"scale set with it off": {func(parent, _ *v1.Workload) {
				v1.SetAnnotation(parent, v1.WorkloadDockerInPodAnnotation, "false")
			}, "false"},
		} {
			ws, parent, child := newEphemeralRunnerStorageFixture("")
			child.Spec.Kind = kind
			v1.SetAnnotation(child, v1.WorkloadAdoptAnnotation, v1.TrueStr)
			tc.mutate(parent, child)
			m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
			assert.NilError(t, m.mutateOnCreation(context.Background(), child), "%s %s", kind, name)
			assert.Equal(t, v1.GetAnnotation(child, v1.WorkloadDockerInPodAnnotation), tc.want, "%s %s", kind, name)
		}
	}
}

// A CI job created without a value whose scale set cannot be read is refused, so that it is not
// stored without one, with an error the caller may retry on.
func TestWorkloadMutateCICDChildDockerInPodScaleSetReadError(t *testing.T) {
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		ws, parent, child := newEphemeralRunnerStorageFixture("")
		child.Spec.Kind = kind
		base := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()
		m := &WorkloadMutator{Client: interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption) error {
				if _, ok := obj.(*v1.Workload); ok && key.Name == parent.Name {
					return errors.New("the API server is not reachable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})}
		err := m.mutateOnCreation(context.Background(), child)
		assert.Assert(t, apierrors.IsInternalError(err), "%s: %v", kind, err)
	}
}

// A CI job that names no scale set and is created without a value is off.
func TestWorkloadMutateCICDChildDockerInPodWithoutScaleSet(t *testing.T) {
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		ws, _, child := newEphemeralRunnerStorageFixture("")
		child.Spec.Kind = kind
		child.Spec.Env = nil
		m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws).Build()}
		assert.NilError(t, m.mutateOnCreation(context.Background(), child), kind)
		assert.Equal(t, v1.GetAnnotation(child, v1.WorkloadDockerInPodAnnotation), "false", kind)

		// A value it was created with is kept.
		_, _, own := newEphemeralRunnerStorageFixture("")
		own.Spec.Kind = kind
		own.Spec.Env = nil
		v1.SetAnnotation(own, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
		assert.NilError(t, m.mutateOnCreation(context.Background(), own), kind)
		assert.Equal(t, v1.GetAnnotation(own, v1.WorkloadDockerInPodAnnotation), v1.TrueStr, kind)
	}
}

// A workspace that cannot be read fails the check with that error, not with a refusal.
func TestValidateDockerInPodWorkspaceReadError(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	v := &WorkloadValidator{Client: interceptor.NewClient(base, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the API server is not reachable")
		},
	})}
	err := v.validateDockerInPod(context.Background(), dockerInPodWorkload(common.PytorchJobKind, "native"))
	assert.ErrorContains(t, err, "not reachable")
	assert.Assert(t, !apierrors.IsForbidden(err))
}

// The sandbox control plane may mark a workload for the Docker daemon of Docker in Pod when the
// asserted user holds the privileged grant in the workspace, on create and on update.
func TestSandboxCreatorDockerInPodMarkNeedsPrivilegedGrant(t *testing.T) {
	e := newLongRuntimeEnv(t)
	timeout := 3600
	e.workload.Spec.Timeout = &timeout
	marked := e.workload.DeepCopy()
	v1.SetAnnotation(marked, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
	v1.SetAnnotation(marked, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
	validate := func(workload, oldWorkload *v1.Workload) error {
		return e.validator.validateSandboxIdentity(context.Background(), e.request, workload, oldWorkload)
	}

	for _, oldWorkload := range []*v1.Workload{nil, e.workload, marked} {
		err := validate(marked, oldWorkload)
		assert.Assert(t, apierrors.IsForbidden(err), "%v", err)
		assert.ErrorContains(t, err, "privileged")
	}
	// Without the mark the grant is not asked for.
	unmarked := e.workload.DeepCopy()
	v1.SetAnnotation(unmarked, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
	*e.verbs = nil
	assert.NilError(t, validate(unmarked, nil))
	assert.Assert(t, !slices.Contains(*e.verbs, workspacePrivilegedVerb))

	e.grants[workspacePrivilegedVerb] = true
	for _, oldWorkload := range []*v1.Workload{nil, e.workload, marked} {
		assert.NilError(t, validate(marked, oldWorkload))
	}
}

// An update that keeps the mark asks for the grant only where Docker in Pod takes it, which a
// workspace with external capacity is not. A create and an update that adds the mark always ask.
func TestSandboxCreatorDockerInPodMarkUpdateFollowsTheWorkspace(t *testing.T) {
	for _, external := range []bool{true, false} {
		e := newLongRuntimeEnv(t)
		if external {
			workspace := &v1.Workspace{}
			assert.NilError(t, e.validator.Client.Get(context.Background(),
				client.ObjectKey{Name: e.workload.Spec.Workspace}, workspace))
			v1.SetLabel(workspace, v1.WorkspaceExternalLabel, v1.TrueStr)
			assert.NilError(t, e.validator.Client.Update(context.Background(), workspace))
		}
		timeout := 3600
		e.workload.Spec.Timeout = &timeout
		marked := e.workload.DeepCopy()
		v1.SetAnnotation(marked, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
		v1.SetAnnotation(marked, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
		validate := func(workload, oldWorkload *v1.Workload) error {
			return e.validator.validateSandboxIdentity(context.Background(), e.request, workload, oldWorkload)
		}

		for _, oldWorkload := range []*v1.Workload{nil, e.workload} {
			err := validate(marked, oldWorkload)
			assert.Assert(t, apierrors.IsForbidden(err), "external %v: %v", external, err)
		}
		*e.verbs = nil
		err := validate(marked, marked)
		assert.Equal(t, apierrors.IsForbidden(err), !external, "external %v: %v", external, err)
		assert.Equal(t, slices.Contains(*e.verbs, workspacePrivilegedVerb), !external)
	}
}

// A workload of a kind whose template runs a privileged container, created by the sandbox control
// plane, takes the privileged grant of the asserted user, with Docker in Pod on or off.
func TestSandboxCreatorPrivilegedTemplateKindNeedsPrivilegedGrant(t *testing.T) {
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind,
		common.CICDGithubRunnerKind, common.UnifiedJobKind} {
		for _, dockerInPod := range []string{v1.TrueStr, "false"} {
			e := newLongRuntimeEnv(t)
			_, workload, token := admissionFixtureOfKind(t, e.key, "k1", kind)
			v1.SetAnnotation(workload, longRuntimeAnnotation, token)
			timeout := 3600
			workload.Spec.Timeout = &timeout
			v1.SetAnnotation(workload, v1.WorkloadDockerInPodAnnotation, dockerInPod)

			err := e.validator.validateSandboxIdentity(context.Background(), e.request, workload, nil)
			assert.Assert(t, apierrors.IsForbidden(err), "%s %s: %v", kind, dockerInPod, err)
			assert.ErrorContains(t, err, "privileged")

			e.grants[workspacePrivilegedVerb] = true
			assert.NilError(t, e.validator.validateSandboxIdentity(context.Background(), e.request, workload, nil))
		}
	}
}

// Other kinds keep their own value: a workload that names a scale set does not take its setting.
func TestWorkloadMutateDockerInPodLeavesOtherKinds(t *testing.T) {
	ws, parent, child := newEphemeralRunnerStorageFixture("")
	child.Spec.Kind = common.PytorchJobKind
	v1.SetAnnotation(parent, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
	v1.SetAnnotation(child, v1.WorkloadDockerInPodAnnotation, "false")
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
	assert.NilError(t, m.mutateOnCreation(context.Background(), child))
	assert.Equal(t, v1.GetAnnotation(child, v1.WorkloadDockerInPodAnnotation), "false")
}

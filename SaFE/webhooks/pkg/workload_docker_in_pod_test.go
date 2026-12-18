/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"

	"gotest.tools/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

// A CI job whose scale set does not resolve keeps what it was created with.
func TestWorkloadMutateCICDChildDockerInPodUnresolvedParent(t *testing.T) {
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		ws, parent, child := newEphemeralRunnerStorageFixture("")
		child.Spec.Kind = kind
		v1.SetAnnotation(parent, v1.WorkloadDockerInPodAnnotation, "false")
		// The named scale set lives in another workspace, so it is not trusted.
		parent.Spec.Workspace = "ws2"
		m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(ws, parent).Build()}
		assert.NilError(t, m.mutateOnCreation(context.Background(), child))
		assert.Assert(t, !v1.HasAnnotation(child, v1.WorkloadDockerInPodAnnotation), kind)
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

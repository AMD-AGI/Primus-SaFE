/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// newGithubRunnerTemplate returns the default GithubRunner template ConfigMap of a cluster
// that records the given Docker default.
func newGithubRunnerTemplate(dockerDefault string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      "github-hosted-runner-template",
		Namespace: common.PrimusSafeNamespace,
		Labels: map[string]string{
			v1.WorkloadVersionLabel: common.DefaultVersion,
			v1.WorkloadKindLabel:    common.CICDGithubRunnerKind,
			v1.WorkloadDefaultLabel: v1.TrueStr,
		},
		Annotations: map[string]string{v1.CICDDockerEnabledAnnotation: dockerDefault},
	}}
}

func newHandlerWithTemplates(t *testing.T, objs ...runtime.Object) *Handler {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	return &Handler{Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()}
}

func TestWorkspaceCICDDockerEnabledPatchAndCreate(t *testing.T) {
	h, user := newAdminHandlerWithObjects()

	ws := genMockWorkspace("cluster", "flavor")
	assert.Nil(t, ws.Spec.CICDDockerEnabled)
	require.NoError(t, h.applyWorkspacePatch(context.Background(), ws, user, &view.PatchWorkspaceRequest{}))
	assert.Nil(t, ws.Spec.CICDDockerEnabled, "an empty patch keeps the setting unset")

	require.NoError(t, h.applyWorkspacePatch(context.Background(), ws, user,
		&view.PatchWorkspaceRequest{CICDDockerEnabled: ptr.To(true)}))
	require.NotNil(t, ws.Spec.CICDDockerEnabled)
	assert.True(t, *ws.Spec.CICDDockerEnabled)

	require.NoError(t, h.applyWorkspacePatch(context.Background(), ws, user,
		&view.PatchWorkspaceRequest{CICDDockerEnabled: ptr.To(false)}))
	assert.False(t, *ws.Spec.CICDDockerEnabled)

	created, err := h.generateWorkspace(context.Background(), user, &view.CreateWorkspaceRequest{
		Name: "ci", ClusterId: "cluster", CICDDockerEnabled: ptr.To(true),
	})
	require.NoError(t, err)
	require.NotNil(t, created.Spec.CICDDockerEnabled)
	assert.True(t, *created.Spec.CICDDockerEnabled)

	created, err = h.generateWorkspace(context.Background(), user,
		&view.CreateWorkspaceRequest{Name: "plain", ClusterId: "cluster"})
	require.NoError(t, err)
	assert.Nil(t, created.Spec.CICDDockerEnabled)
}

func TestWorkspaceCICDDockerEnabledNeedsSystemAdmin(t *testing.T) {
	h, _ := newAdminHandlerWithObjects()
	manager := genMockUser()
	manager.Name = "manager"
	manager.Spec.Roles = nil

	ws := genMockWorkspace("cluster", "flavor")
	err := h.applyWorkspacePatch(context.Background(), ws, manager,
		&view.PatchWorkspaceRequest{CICDDockerEnabled: ptr.To(true)})
	require.Error(t, err)
	assert.Nil(t, ws.Spec.CICDDockerEnabled)

	ws.Spec.CICDDockerEnabled = ptr.To(true)
	require.NoError(t, h.applyWorkspacePatch(context.Background(), ws, manager,
		&view.PatchWorkspaceRequest{CICDDockerEnabled: ptr.To(true)}), "an unchanged value needs no admin")
	assert.Error(t, h.authorizeCICDDockerChange(context.Background(), manager))
}

func TestWorkspaceResponseCICDDockerEnabled(t *testing.T) {
	tests := []struct {
		name      string
		templates []runtime.Object
		setting   *bool
		want      bool
	}{
		{"unset follows a cluster default of true", []runtime.Object{newGithubRunnerTemplate("true")}, nil, true},
		{"unset follows a cluster default of false", []runtime.Object{newGithubRunnerTemplate("false")}, nil, false},
		{"unset without a template is off", nil, nil, false},
		{"workspace on overrides default false", []runtime.Object{newGithubRunnerTemplate("false")}, ptr.To(true), true},
		{"workspace off overrides default true", []runtime.Object{newGithubRunnerTemplate("true")}, ptr.To(false), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHandlerWithTemplates(t, tt.templates...)
			ws := genMockWorkspace("cluster", "flavor")
			ws.Spec.CICDDockerEnabled = tt.setting
			assert.Equal(t, tt.want, h.cvtToWorkspaceResponseItem(context.Background(), ws).CICDDockerEnabled)
		})
	}
}

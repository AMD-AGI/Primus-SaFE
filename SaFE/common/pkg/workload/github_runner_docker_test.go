/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestIsGithubRunnerDockerEnabled(t *testing.T) {
	template := func(value string) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{}}
		if value != "" {
			v1.SetAnnotation(cm, v1.CICDDockerEnabledAnnotation, value)
		}
		return cm
	}
	workspace := func(setting *bool) *v1.Workspace {
		return &v1.Workspace{Spec: v1.WorkspaceSpec{CICDDockerEnabled: setting}}
	}
	tests := []struct {
		name      string
		workspace *v1.Workspace
		template  *corev1.ConfigMap
		want      bool
	}{
		{"unset follows true", workspace(nil), template("true"), true},
		{"unset follows false", workspace(nil), template("false"), false},
		{"unset without annotation is off", workspace(nil), template(""), false},
		{"unset without template is off", workspace(nil), nil, false},
		{"nil workspace follows the template", nil, template("true"), true},
		{"workspace on wins", workspace(ptr.To(true)), template("false"), true},
		{"workspace off wins", workspace(ptr.To(false)), template("true"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, IsGithubRunnerDockerEnabled(tt.workspace, tt.template), tt.want)
		})
	}
}

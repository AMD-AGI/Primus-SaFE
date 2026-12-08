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
	workload := func(authorized bool) *v1.Workload {
		w := &v1.Workload{}
		if authorized {
			v1.SetAnnotation(w, v1.WorkloadCICDDockerAnnotation, v1.TrueStr)
		}
		return w
	}
	tests := []struct {
		name     string
		workload *v1.Workload
		template *corev1.ConfigMap
		want     bool
	}{
		{"default on", workload(false), template("true"), true},
		{"default off", workload(false), template("false"), false},
		{"no annotation is off", workload(false), template(""), false},
		{"no template is off", workload(false), nil, false},
		{"authorized wins over default off", workload(true), template("false"), true},
		{"authorized without template", workload(true), nil, true},
		{"nil workload follows the template", nil, template("true"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, IsGithubRunnerDockerEnabled(tt.workload, tt.template), tt.want)
		})
	}
}

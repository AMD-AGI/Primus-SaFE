/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// GithubRunnerDockerDefault returns the cluster default of the Docker sidecar,
// which the chart records on the GithubRunner template ConfigMap.
func GithubRunnerDockerDefault(template *corev1.ConfigMap) bool {
	return template != nil && v1.GetAnnotation(template, v1.CICDDockerEnabledAnnotation) == v1.TrueStr
}

// IsGithubRunnerDockerEnabled reports whether the GithubRunner pods of the workload run a
// Docker sidecar: the workload was authorized for it, or the template default is on.
func IsGithubRunnerDockerEnabled(w *v1.Workload, template *corev1.ConfigMap) bool {
	if w != nil && v1.GetAnnotation(w, v1.WorkloadCICDDockerAnnotation) == v1.TrueStr {
		return true
	}
	return GithubRunnerDockerDefault(template)
}

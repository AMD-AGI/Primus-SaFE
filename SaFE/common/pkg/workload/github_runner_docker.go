/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// GithubRunnerDockerDefault returns the cluster default of the Docker sidecar,
// which the chart records on the GithubRunner template ConfigMap.
func GithubRunnerDockerDefault(template *corev1.ConfigMap) bool {
	return template != nil && v1.GetAnnotation(template, v1.CICDDockerEnabledAnnotation) == v1.TrueStr
}

// IsGithubRunnerDockerEnabled reports whether the GithubRunner pods of the workspace run a
// Docker sidecar: the workspace setting when it is set, otherwise the template default.
func IsGithubRunnerDockerEnabled(workspace *v1.Workspace, template *corev1.ConfigMap) bool {
	if workspace != nil && workspace.Spec.CICDDockerEnabled != nil {
		return *workspace.Spec.CICDDockerEnabled
	}
	return GithubRunnerDockerDefault(template)
}

// ResolveGithubRunnerDocker reports whether the GithubRunner pods of the workspace run a Docker
// sidecar. The template of the workspace's cluster is read only when the workspace does not set it,
// and a missing template means Docker is off.
func ResolveGithubRunnerDocker(ctx context.Context, cli client.Client, workspace *v1.Workspace) bool {
	if workspace.Spec.CICDDockerEnabled != nil {
		return *workspace.Spec.CICDDockerEnabled
	}
	gvk := schema.GroupVersionKind{Version: common.DefaultVersion, Kind: common.CICDGithubRunnerKind}
	template, err := GetWorkloadTemplate(ctx, cli, gvk, workspace.Spec.Cluster)
	if err != nil {
		return false
	}
	return GithubRunnerDockerDefault(template)
}

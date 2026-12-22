/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// dockerTemplateKinds are the CI/CD kinds whose stock templates carried a Docker daemon before
// WorkloadDockerInPodAnnotation existed, and the scale set that creates them. A workload of these
// kinds without the annotation keeps the daemon.
var dockerTemplateKinds = map[string]struct{}{
	common.CICDScaleRunnerSetKind:  {},
	common.CICDEphemeralRunnerKind: {},
	common.UnifiedJobKind:          {},
}

// DockerInPod reports whether the workload's pods get a Docker endpoint. The workload's
// WorkloadDockerInPodAnnotation decides; a workload without it has one only when its kind is in
// dockerTemplateKinds.
func DockerInPod(w *v1.Workload) bool {
	if w == nil {
		return false
	}
	if v1.HasAnnotation(w, v1.WorkloadDockerInPodAnnotation) {
		return v1.GetAnnotation(w, v1.WorkloadDockerInPodAnnotation) == v1.TrueStr
	}
	return DockerInPodWithoutValue(w.SpecKind())
}

// DockerInPodWithoutValue reports whether a workload of the kind that records no Docker in Pod
// value has a Docker endpoint: only the kinds in dockerTemplateKinds do.
func DockerInPodWithoutValue(kind string) bool {
	_, ok := dockerTemplateKinds[kind]
	return ok
}

// DockerInPodNeedsGrant reports whether Docker in Pod on the workload takes the workload/privileged
// grant: the pods run a privileged Docker daemon sidecar, which is the case in a workspace without
// external capacity. A kind with a privileged template is authorized by workload/cicd-privileged
// instead, and on external capacity the node serves each pod its own confined Docker socket.
func DockerInPodNeedsGrant(w *v1.Workload, workspace *v1.Workspace) bool {
	if !DockerInPod(w) || HasPrivilegedTemplate(w) {
		return false
	}
	return workspace == nil || !v1.IsExternalWorkspace(workspace)
}

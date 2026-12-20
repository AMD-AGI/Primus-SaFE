/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// mutateCICDChildDockerInPod makes an EphemeralRunner or UnifiedJob take Docker in Pod from the
// AutoscalingRunnerSet it runs for. The runner and unified-job proxies create these children
// without the field, so the scale set is the one place the setting is chosen. A child that names
// no scale set and carries no value is off. A child whose named scale set cannot be resolved keeps
// the value it carries, and is refused when it carries none, so every child is stored with a value:
// with an internal error when the scale set cannot be read, which the caller may retry on. A child
// imported from an adopted cluster that carries no value and resolves no scale set runs with what
// its kind runs with when it carries none (commonworkload.DockerInPodWithoutValue).
func (m *WorkloadMutator) mutateCICDChildDockerInPod(ctx context.Context, workload *v1.Workload) error {
	if !commonworkload.IsCICDEphemeralRunner(workload) && workload.SpecKind() != common.UnifiedJobKind {
		return nil
	}
	carriesValue := v1.HasAnnotation(workload, v1.WorkloadDockerInPodAnnotation)
	withoutScaleSet := strconv.FormatBool(
		v1.IsAdoptedWorkload(workload) && commonworkload.DockerInPodWithoutValue(workload.SpecKind()))
	if workload.GetEnv(common.ScaleRunnerSetID) == "" {
		if !carriesValue {
			v1.SetAnnotation(workload, v1.WorkloadDockerInPodAnnotation, withoutScaleSet)
		}
		return nil
	}
	parent, err := cicdScaleSetOf(ctx, m.Client, workload)
	if err == nil && parent == nil {
		err = commonerrors.NewBadRequest(fmt.Sprintf(
			"env.%s: expected a scale set Workload of the same workspace and cluster", common.ScaleRunnerSetID))
	}
	if err != nil {
		if carriesValue {
			klog.ErrorS(err, "failed to resolve the scale set of the CI/CD workload", "workload", workload.Name)
			return nil
		}
		if v1.IsAdoptedWorkload(workload) {
			v1.SetAnnotation(workload, v1.WorkloadDockerInPodAnnotation, withoutScaleSet)
			return nil
		}
		readErr := m.Get(ctx, client.ObjectKey{Name: workload.GetEnv(common.ScaleRunnerSetID)}, &v1.Workload{})
		if readErr != nil && !apierrors.IsNotFound(readErr) {
			return commonerrors.NewInternalError(fmt.Sprintf(
				"env.%s: the scale set Workload could not be read, retry later: %v", common.ScaleRunnerSetID, readErr))
		}
		return err
	}
	v1.SetAnnotation(workload, v1.WorkloadDockerInPodAnnotation,
		strconv.FormatBool(commonworkload.DockerInPod(parent)))
	return nil
}

// cicdScaleSetOf returns the AutoscalingRunnerSet an EphemeralRunner or UnifiedJob runs for, or nil
// for another kind or when there is none. An EphemeralRunner resolves it through its controller
// reference (commonworkload.ResolveCICDProxySource); a UnifiedJob names it in SCALE_RUNNER_SET_ID,
// and it counts only as a scale set of the same workspace and cluster.
func cicdScaleSetOf(ctx context.Context, reader client.Reader, workload *v1.Workload) (*v1.Workload, error) {
	if commonworkload.IsCICDEphemeralRunner(workload) {
		return commonworkload.ResolveCICDProxySource(ctx, reader, workload)
	}
	if workload.SpecKind() != common.UnifiedJobKind {
		return nil, nil
	}
	name := workload.GetEnv(common.ScaleRunnerSetID)
	if name == "" {
		return nil, nil
	}
	parent := &v1.Workload{}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, parent); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !commonworkload.IsCICDScalingRunnerSet(parent) || parent.Spec.Workspace != workload.Spec.Workspace ||
		v1.GetClusterId(parent) != v1.GetClusterId(workload) {
		return nil, nil
	}
	return parent, nil
}

// validateDockerInPod checks a workload created with Docker in Pod. A Sandbox with egress control is
// refused: a container started through the Docker endpoint shares the Pod's network namespace. In a
// workspace with external capacity nothing more is needed, and a kind with a privileged template is
// authorized by workload/cicd-privileged. Any other workload runs a privileged Docker daemon, which
// needs the workload/privileged grant in the workspace, recorded with
// WorkloadDockerInPodAuthzAnnotation: the apiserver sets it once it has checked the grant, and the
// sandbox control plane may set it for an asserted user who holds the grant (validateSandboxIdentity).
func (v *WorkloadValidator) validateDockerInPod(ctx context.Context, workload *v1.Workload) error {
	if !commonworkload.DockerInPod(workload) {
		return nil
	}
	if commonworkload.IsSandBox(workload) &&
		v1.GetAnnotation(workload, v1.WorkloadEgressControlAnnotation) == v1.TrueStr {
		return commonerrors.NewBadRequest("Docker in Pod is not available for a sandbox with egress control")
	}
	if !commonworkload.DockerInPodNeedsGrant(workload, nil) ||
		v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) == v1.TrueStr {
		return nil
	}
	workspace, err := getWorkspace(ctx, v.Client, workload.Spec.Workspace)
	if err != nil {
		return err
	}
	if !commonworkload.DockerInPodNeedsGrant(workload, workspace) {
		return nil
	}
	return commonerrors.NewForbidden(fmt.Sprintf("Docker in Pod runs a privileged Docker daemon in "+
		"workspace %s; turning it on requires the %s grant in the workspace",
		workload.Spec.Workspace, workloadPrivilegedKind))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func dockerInPodWorkload(kind, value string) *v1.Workload {
	w := &v1.Workload{}
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: kind, Version: "v1"}
	if value != "" {
		v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, value)
	}
	return w
}

// A workload follows its annotation. Without one, only the kinds whose template always carried a
// Docker daemon keep it.
func TestDockerInPod(t *testing.T) {
	for _, c := range []struct {
		kind, value string
		want        bool
	}{
		{common.PytorchJobKind, "", false},
		{common.PytorchJobKind, v1.TrueStr, true},
		{common.PytorchJobKind, "false", false},
		{common.AuthoringKind, v1.TrueStr, true},
		{common.SandboxKind, v1.TrueStr, true},
		{common.CICDGithubRunnerKind, "", false},
		{common.CICDGithubRunnerKind, v1.TrueStr, true},
		{common.CICDScaleRunnerSetKind, "", true},
		{common.CICDScaleRunnerSetKind, "false", false},
		{common.CICDEphemeralRunnerKind, "", true},
		{common.CICDEphemeralRunnerKind, "false", false},
		{common.CICDEphemeralRunnerKind, v1.TrueStr, true},
		{common.UnifiedJobKind, "", true},
		{common.UnifiedJobKind, "false", false},
	} {
		assert.Equal(t, c.want, DockerInPod(dockerInPodWorkload(c.kind, c.value)), "%s %q", c.kind, c.value)
	}
	assert.False(t, DockerInPod(nil))
}

// Only a workload with Docker in Pod, of a kind without a privileged template, in a workspace
// without external capacity needs the grant.
func TestDockerInPodNeedsGrant(t *testing.T) {
	native := &v1.Workspace{}
	external := &v1.Workspace{}
	v1.SetLabel(external, v1.WorkspaceExternalLabel, v1.TrueStr)

	assert.True(t, DockerInPodNeedsGrant(dockerInPodWorkload(common.PytorchJobKind, v1.TrueStr), native))
	assert.True(t, DockerInPodNeedsGrant(dockerInPodWorkload(common.SandboxKind, v1.TrueStr), nil))
	assert.False(t, DockerInPodNeedsGrant(dockerInPodWorkload(common.PytorchJobKind, v1.TrueStr), external))
	assert.False(t, DockerInPodNeedsGrant(dockerInPodWorkload(common.PytorchJobKind, ""), native))
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind,
		common.CICDGithubRunnerKind, common.UnifiedJobKind} {
		assert.False(t, DockerInPodNeedsGrant(dockerInPodWorkload(kind, v1.TrueStr), native), kind)
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// The kinds whose Pods discover each other through the Kubernetes API read every Pod of the workspace; the others do not.
func TestHasPodReaderTemplate(t *testing.T) {
	for kind, want := range map[string]bool{
		common.MonarchJob: true, common.MonarchClient: true, common.MonarchMesh: true, common.InferaDeploymentKind: true,
		common.DynamoDeploymentKind: true, common.PytorchJobKind: false, common.DeploymentKind: false, common.SandboxKind: false,
	} {
		w := &v1.Workload{Spec: v1.WorkloadSpec{GroupVersionKind: v1.GroupVersionKind{Kind: kind}}}
		require.Equal(t, want, HasPodReaderTemplate(w), kind)
	}
}

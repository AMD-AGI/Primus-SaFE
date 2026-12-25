/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// podReaderTemplateKinds are the kinds whose Pods find each other through the Kubernetes API, with a
// ServiceAccount that reads every Pod of the workspace.
var podReaderTemplateKinds = map[string]struct{}{
	common.MonarchJob:           {},
	common.MonarchClient:        {},
	common.MonarchMesh:          {},
	common.InferaDeploymentKind: {},
	common.DynamoDeploymentKind: {},
}

// HasPodReaderTemplate reports whether the workload's kind gives its Pods a ServiceAccount that reads the
// Pods of the workspace, with their environment, whoever they belong to.
func HasPodReaderTemplate(w *v1.Workload) bool {
	_, ok := podReaderTemplateKinds[w.SpecKind()]
	return ok
}

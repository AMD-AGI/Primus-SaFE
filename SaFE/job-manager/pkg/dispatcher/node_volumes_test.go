/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"strings"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// A workload with the node volumes off gets an empty volume in the place of each node path of its template, and keeps its
// own hostpath entries.
func TestNodeVolumesOff(t *testing.T) {
	for _, kind := range []string{common.PytorchJobKind, common.DeploymentKind} {
		for _, off := range []bool{false, true} {
			obj, workload, spec := renderWorkload(t, kind, readWriteWorkspace(), []string{"/apps/runs"}, func(w *v1.Workload) {
				metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
				if off {
					metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
				}
			})
			volumes, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &spec, "volumes"))
			assert.NilError(t, err)
			var nodeLog, own bool
			for _, v := range volumes {
				if hp, _ := v.(map[string]any)["hostPath"].(map[string]any); hp != nil {
					nodeLog = nodeLog || hp["path"] == "/var/log"
					own = own || strings.HasPrefix(hp["path"].(string), "/apps")
				}
			}
			assert.Equal(t, nodeLog, !off, kind)
			assert.Assert(t, own, kind)
		}
	}
}

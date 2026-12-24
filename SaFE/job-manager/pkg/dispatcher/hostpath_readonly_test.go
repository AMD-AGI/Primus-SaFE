/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"strings"
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// A workload of any kind mounts the hostpath entries its read-only annotation lists read-only and its other entries as
// before, on the cluster's own nodes and on external capacity. An annotation that cannot be read makes every entry
// read-only.
func TestReadOnlyHostPathAnnotation(t *testing.T) {
	hostpaths := []string{"/apps/models/", "/apps/runs"}
	for _, kind := range []string{common.PytorchJobKind, common.JobKind, common.DeploymentKind} {
		for value, want := range map[string]map[string]bool{
			`["/apps/models"]`: {"/apps/models/": true, "/apps/runs": false},
			``:                 {"/apps/models/": false, "/apps/runs": false},
			`/apps/models`:     {"/apps/models/": true, "/apps/runs": true},
		} {
			obj, workload, spec := renderWorkload(t, kind, readWriteWorkspace(), hostpaths, func(w *v1.Workload) {
				metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
				if value != "" {
					metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadOnlyAnnotation, value)
				}
			})
			got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
			assert.DeepEqual(t, got["containers"], want)
		}
	}
}

// Such an entry is read-only with the mounts below it on the cluster's own nodes.
func TestReadOnlyHostPathAnnotationIsRecursive(t *testing.T) {
	obj, workload, spec := renderWorkload(t, common.PytorchJobKind, readWriteWorkspace(), []string{"/apps/models", "/apps/runs"}, func(w *v1.Workload) {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadOnlyAnnotation, `["/apps/models"]`)
	})
	containers, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &spec, "containers"))
	assert.NilError(t, err)
	got := map[string]any{}
	for _, m := range containers[0].(map[string]any)["volumeMounts"].([]any) {
		if mount := m.(map[string]any); strings.HasPrefix(mount["mountPath"].(string), "/apps/") {
			got[mount["mountPath"].(string)] = mount["recursiveReadOnly"]
		}
	}
	assert.DeepEqual(t, got, map[string]any{"/apps/models": string(corev1.RecursiveReadOnlyIfPossible), "/apps/runs": nil})
}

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

// On external capacity a read-only entry is its own hostPath, mounted read-only.
func TestReadOnlyHostPathAnnotationOnExternalCapacity(t *testing.T) {
	withUserDirMounts(t, true)
	pod := renderPodMounts(t, common.PytorchJobKind, readWriteWorkspace(), []string{"/apps/models", "/apps/runs"}, func(w *v1.Workload) {
		externalPlacement(w)
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadOnlyAnnotation, `["/apps/models"]`)
	})
	assert.DeepEqual(t, pod.mounts["containers"], map[string]renderedMount{
		"/apps/models": {HostPath: "/apps/models", HostType: "Directory", ReadOnly: true},
		"/apps/runs":   {HostPath: "/apps/runs", HostType: "Directory"},
	})
}

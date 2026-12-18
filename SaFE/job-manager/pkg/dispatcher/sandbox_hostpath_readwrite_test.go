/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// A sandbox with workspace storage off mounts the hostpath entries its read-write annotation lists
// read-write and its other entries read-only, in the main and the init containers. Without the
// annotation, or with one that cannot be read, every entry is read-only.
func TestSandboxReadWriteHostPath(t *testing.T) {
	hostpaths := []string{"/apps/models", "/apps/tickets/t1"}
	withReadWrite := func(value string) func(*v1.Workload) {
		return func(w *v1.Workload) {
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			if value != "" {
				metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, value)
			}
		}
	}
	for _, c := range []struct {
		readWrite string
		want      map[string]bool
	}{
		{`["/apps/tickets/t1"]`, map[string]bool{"/apps/models": true, "/apps/tickets/t1": false}},
		{`["/apps/models","/apps/tickets/t1"]`, map[string]bool{"/apps/models": false, "/apps/tickets/t1": false}},
		{``, map[string]bool{"/apps/models": true, "/apps/tickets/t1": true}},
		{`[]`, map[string]bool{"/apps/models": true, "/apps/tickets/t1": true}},
		{`/apps/tickets/t1`, map[string]bool{"/apps/models": true, "/apps/tickets/t1": true}},
	} {
		obj, workload, spec := renderWorkload(t, common.SandboxKind, readWriteWorkspace(), hostpaths, withReadWrite(c.readWrite))
		got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
		assert.DeepEqual(t, got["containers"], c.want)
		if len(got["initContainers"]) > 0 {
			assert.DeepEqual(t, got["initContainers"], c.want)
		}
	}
}

// The read-write annotation changes nothing for a sandbox with read-only workspace storage: an
// entry under a workspace hostpath volume stays read-only.
func TestSandboxReadWriteHostPathWithReadOnlyStorage(t *testing.T) {
	obj, workload, spec := renderWorkload(t, common.SandboxKind, readWriteWorkspace(), []string{"/apps/tickets/t1"},
		func(w *v1.Workload) {
			readOnlyStorage(w)
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
		})
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.Equal(t, got["containers"]["/apps/tickets/t1"], true)
}

// A sandbox on external capacity mounts every hostpath entry read-only, whatever its read-write
// annotation lists.
func TestSandboxReadWriteHostPathOnExternalCapacity(t *testing.T) {
	obj, workload, spec := renderWorkload(t, common.SandboxKind, readWriteWorkspace(), []string{"/apps"},
		func(w *v1.Workload) {
			externalPlacement(w)
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps"]`)
		})
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps": true})
}

// A sandbox with an entry the workspace no longer declares for sandboxes (its volume was removed,
// or no longer applies to the Sandbox scope) is not rendered, with or without the read-write
// annotation. A workload of another kind keeps such an entry.
func TestSandboxHostPathNoLongerDeclared(t *testing.T) {
	removed := readWriteWorkspace()
	removed.Spec.Volumes = removed.Spec.Volumes[:1]
	rescoped := readWriteWorkspace()
	rescoped.Spec.Volumes[1].Scopes = []v1.WorkspaceScope{v1.TrainScope}
	storageOff := func(w *v1.Workload) {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
	}
	readWrite := func(w *v1.Workload) {
		storageOff(w)
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
	}
	for _, workspace := range []*v1.Workspace{removed, rescoped} {
		for _, mutate := range []func(*v1.Workload){storageOff, readWrite} {
			_, _, _, err := renderWorkloadErr(t, common.SandboxKind, workspace, []string{"/apps/tickets/t1"}, mutate)
			assert.ErrorContains(t, err, `hostpath "/apps/tickets/t1" of the sandbox is not declared by workspace`)
		}
	}
	_, _, _, err := renderWorkloadErr(t, common.SandboxKind, readWriteWorkspace(), []string{"/apps/tickets/t1"}, storageOff)
	assert.NilError(t, err)
	_, _, _, err = renderWorkloadErr(t, common.PytorchJobKind, removed, []string{"/apps/tickets/t1"}, nil)
	assert.NilError(t, err)
}

// An entry under a volume with user directories is mounted read-only, whatever the read-write
// annotation lists.
func TestSandboxReadWriteHostPathUnderUserDirs(t *testing.T) {
	workspace := readWriteWorkspace()
	workspace.Spec.Volumes[1].EnableUserDir = true
	obj, workload, spec := renderWorkload(t, common.SandboxKind, workspace, []string{"/apps/tickets/t1"},
		func(w *v1.Workload) {
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
		})
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps/tickets/t1": true})
}

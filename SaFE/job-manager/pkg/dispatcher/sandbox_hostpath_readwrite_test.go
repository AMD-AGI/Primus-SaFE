/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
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

// A sandbox on external capacity mounts each hostpath entry as its own hostPath, without subPath,
// read-write when its read-write annotation lists the entry and read-only otherwise. An entry
// below the directory of a volume is rendered only with user directories mounted for external Pods.
func TestSandboxReadWriteHostPathOnExternalCapacity(t *testing.T) {
	external := func(readWrite string) func(*v1.Workload) {
		return func(w *v1.Workload) {
			externalPlacement(w)
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, readWrite)
		}
	}
	pod := renderPodMounts(t, common.SandboxKind, readWriteWorkspace(), []string{"/apps"}, external(`["/apps"]`))
	assert.DeepEqual(t, pod.mounts["containers"], map[string]renderedMount{
		"/apps": {HostPath: "/apps", HostType: "Directory"},
	})
	hostpaths := []string{"/apps/models", "/apps/tickets/t1"}
	_, _, _, err := renderWorkloadErr(t, common.SandboxKind, readWriteWorkspace(), hostpaths,
		external(`["/apps/tickets/t1"]`))
	assert.ErrorContains(t, err, `is below the declared root "/apps"`)

	withUserDirMounts(t, true)
	pod = renderPodMounts(t, common.SandboxKind, readWriteWorkspace(), hostpaths, external(`["/apps/tickets/t1"]`))
	assert.DeepEqual(t, pod.mounts["containers"], map[string]renderedMount{
		"/apps/models":     {HostPath: "/apps/models", HostType: "Directory", ReadOnly: true},
		"/apps/tickets/t1": {HostPath: "/apps/tickets/t1", HostType: "Directory"},
	})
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

// An entry under a volume nested in another is mounted read-only, whatever the read-write
// annotation lists; an entry beside the nested volume is mounted read-write.
func TestSandboxReadWriteHostPathUnderNestedVolume(t *testing.T) {
	workspace := readWriteWorkspace()
	workspace.Spec.Volumes = append(workspace.Spec.Volumes, v1.WorkspaceVolume{
		Id: 3, Type: v1.HOSTPATH, MountPath: "/frozen", HostPath: "/apps/frozen", AccessMode: corev1.ReadOnlyMany,
	})
	obj, workload, spec := renderWorkload(t, common.SandboxKind, workspace, []string{"/apps/frozen/t1", "/apps/tickets/t1"},
		func(w *v1.Workload) {
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation,
				`["/apps/frozen/t1","/apps/tickets/t1"]`)
		})
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps/frozen/t1": true, "/apps/tickets/t1": false})
}

// A sandbox with a read-write entry is not rendered while a workspace of the same cluster mounts a
// directory that contains the entry's volume. A workspace of another cluster that does, and a
// sandbox without a read-write entry, change nothing.
func TestSandboxReadWriteHostPathUnderOtherWorkspace(t *testing.T) {
	above := readWriteWorkspace()
	above.Name = "ws-above"
	above.Spec.Volumes = []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/all", HostPath: "/"}}
	elsewhere := above.DeepCopy()
	elsewhere.Spec.Cluster = "another-cluster"
	storageOff := func(w *v1.Workload) {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
	}
	readWrite := func(w *v1.Workload) {
		storageOff(w)
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
	}
	hostpaths := []string{"/apps/tickets/t1"}
	_, _, _, err := renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(), []*v1.Workspace{above}, hostpaths, readWrite)
	assert.ErrorContains(t, err, "workspace ws-above mounts /, which contains the volume /apps of /apps/tickets/t1")
	_, _, _, err = renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(), []*v1.Workspace{above}, hostpaths, storageOff)
	assert.NilError(t, err)
	obj, workload, spec, err := renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(),
		[]*v1.Workspace{elsewhere}, hostpaths, readWrite)
	assert.NilError(t, err)
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps/tickets/t1": false})
}

// A sandbox with a read-write entry is not rendered while a workspace of the same cluster mounts a
// directory inside the entry. An entry beside that directory, a workspace of another cluster, and
// a sandbox without a read-write entry change nothing.
func TestSandboxReadWriteHostPathAboveOtherWorkspace(t *testing.T) {
	inner := readWriteWorkspace()
	inner.Name = "ws-inner"
	inner.Spec.Volumes = []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/t", HostPath: "/apps/tickets"}}
	elsewhere := inner.DeepCopy()
	elsewhere.Spec.Cluster = "another-cluster"
	storageOff := func(w *v1.Workload) {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
	}
	readWrite := func(value string) func(*v1.Workload) {
		return func(w *v1.Workload) {
			storageOff(w)
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, value)
		}
	}
	_, _, _, err := renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(), []*v1.Workspace{inner},
		[]string{"/apps/"}, readWrite(`["/apps"]`))
	assert.ErrorContains(t, err,
		"the read-write hostpath /apps/ of the sandbox reaches /apps/tickets, which workspace ws-inner mounts")
	_, _, _, err = renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(), []*v1.Workspace{inner},
		[]string{"/apps"}, storageOff)
	assert.NilError(t, err)
	_, _, _, err = renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(), []*v1.Workspace{inner},
		[]string{"/apps/cache"}, readWrite(`["/apps/cache"]`))
	assert.NilError(t, err)
	obj, workload, spec, err := renderWorkloadAmong(t, common.SandboxKind, readWriteWorkspace(),
		[]*v1.Workspace{elsewhere}, []string{"/apps"}, readWrite(`["/apps"]`))
	assert.NilError(t, err)
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps": false})
}

// An entry that is a read-only shared path of a volume, lies under one or contains one is mounted
// read-only, whatever the read-write annotation lists, on the cluster's own nodes and on external
// capacity; an entry beside the shared path is mounted read-write.
func TestSandboxReadWriteHostPathUnderReadOnlySharedPath(t *testing.T) {
	workspace := readWriteWorkspace()
	workspace.Spec.Volumes[1].SharedPaths = []v1.WorkspaceSharedPath{{Path: "models", ReadOnly: true}, {Path: "cache"}}
	readWrite := func(value string) func(*v1.Workload) {
		return func(w *v1.Workload) {
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, value)
		}
	}
	hostpaths := []string{"/apps/models/m1", "/apps/cache", "/apps/tickets/t1"}
	all := `["/apps/models/m1","/apps/cache","/apps/tickets/t1"]`
	obj, workload, spec := renderWorkload(t, common.SandboxKind, workspace, hostpaths, readWrite(all))
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{
		"/apps/models/m1": true, "/apps/cache": false, "/apps/tickets/t1": false})

	obj, workload, spec = renderWorkload(t, common.SandboxKind, workspace, []string{"/apps"}, readWrite(`["/apps"]`))
	got = mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/apps": true})

	withUserDirMounts(t, true)
	pod := renderPodMounts(t, common.SandboxKind, workspace, hostpaths, func(w *v1.Workload) {
		externalPlacement(w)
		readWrite(all)(w)
	})
	assert.DeepEqual(t, pod.mounts["containers"], map[string]renderedMount{
		"/apps/models/m1":  {HostPath: "/apps/models/m1", HostType: "Directory", ReadOnly: true},
		"/apps/cache":      {HostPath: "/apps/cache", HostType: "Directory"},
		"/apps/tickets/t1": {HostPath: "/apps/tickets/t1", HostType: "Directory"},
	})
}

// A failure to list the workspaces for a read-write entry is returned as it is, so that the
// sandbox is rendered again; the refusal of an entry is not retried.
func TestSandboxReadWriteHostPathListFailure(t *testing.T) {
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	workspace := readWriteWorkspace()
	listFailed := errors.New("list workspaces: context deadline exceeded")
	r := DispatcherReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(workspace).
		WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList,
			...client.ListOption) error {
			return listFailed
		}}).Build()}
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.Workspace = workspace.Name
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: common.DefaultVersion, Kind: common.SandboxKind}
	workload.Spec.Hostpath = []string{"/apps/tickets/t1"}
	metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
	metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
	_, err = r.generateK8sObject(context.Background(), workload, nil)
	assert.Assert(t, errors.Is(err, listFailed), "%v", err)
	assert.Equal(t, commonerrors.IsNonRetryableError(err), false)

	above := readWriteWorkspace()
	above.Name = "ws-above"
	above.Spec.Volumes = []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/all", HostPath: "/"}}
	_, _, _, err = renderWorkloadAmong(t, common.SandboxKind, workspace, []*v1.Workspace{above},
		workload.Spec.Hostpath, func(w *v1.Workload) { w.Annotations = workload.Annotations })
	assert.ErrorContains(t, err, "workspace ws-above mounts /")
	assert.Equal(t, commonerrors.IsNonRetryableError(err), true)
}

// An entry under a volume that mounts a directory below its hostPath is mounted read-only,
// whatever the read-write annotation lists.
func TestSandboxReadWriteHostPathUnderVolumeSubPath(t *testing.T) {
	workspace := readWriteWorkspace()
	workspace.Spec.Volumes[1].HostPath = "/srv"
	workspace.Spec.Volumes[1].SubPath = "apps"
	obj, workload, spec := renderWorkload(t, common.SandboxKind, workspace, []string{"/srv/apps/t1"},
		func(w *v1.Workload) {
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/srv/apps/t1"]`)
		})
	got := mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)
	assert.DeepEqual(t, got["containers"], map[string]bool{"/srv/apps/t1": true})
}

// recursiveReadOnly returns the recursiveReadOnly field of every spec.hostpath mount of the
// rendered Pod's main containers, keyed by mount path, "" when the mount does not set it.
func recursiveReadOnly(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload,
	spec v1.ResourceSpec) map[string]string {
	t.Helper()
	containers, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &spec, "containers"))
	assert.NilError(t, err)
	result := map[string]string{}
	for _, ctr := range containers {
		mounts, _ := ctr.(map[string]interface{})["volumeMounts"].([]interface{})
		for _, mount := range mounts {
			m := mount.(map[string]interface{})
			if strings.HasPrefix(m["name"].(string), "hostpath-") {
				mode, _ := m["recursiveReadOnly"].(string)
				result[m["mountPath"].(string)] = mode
			}
		}
	}
	return result
}

// A sandbox on the cluster's own nodes asks for its read-only hostpath entries to be read-only
// with the mounts below them (recursiveReadOnly IfPossible). A read-write entry, a sandbox on
// external capacity and a workload of another kind do not set it.
func TestSandboxReadOnlyHostPathIsRecursive(t *testing.T) {
	readWrite := func(w *v1.Workload) {
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
		metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.WorkloadHostPathReadWriteAnnotation, `["/apps/tickets/t1"]`)
	}
	obj, workload, spec := renderWorkload(t, common.SandboxKind, readWriteWorkspace(),
		[]string{"/apps/models", "/apps/tickets/t1"}, readWrite)
	assert.DeepEqual(t, recursiveReadOnly(t, obj, workload, spec),
		map[string]string{"/apps/models": "IfPossible", "/apps/tickets/t1": ""})

	obj, workload, spec = renderWorkload(t, common.SandboxKind, readWriteWorkspace(), []string{"/apps"},
		func(w *v1.Workload) {
			externalPlacement(w)
			metav1.SetMetaDataAnnotation(&w.ObjectMeta, v1.UseWorkspaceStorageAnnotation, "false")
		})
	assert.DeepEqual(t, recursiveReadOnly(t, obj, workload, spec), map[string]string{"/apps": ""})

	readOnly := readWriteWorkspace()
	readOnly.Spec.Volumes[1].AccessMode = corev1.ReadOnlyMany
	obj, workload, spec = renderWorkload(t, common.PytorchJobKind, readOnly, []string{"/apps/models"}, nil)
	assert.Equal(t, mountReadOnly(t, obj, workload, spec, workspaceOrHostPathVolume)["containers"]["/apps/models"], true)
	assert.Equal(t, recursiveReadOnly(t, obj, workload, spec)["/apps/models"], "")
}

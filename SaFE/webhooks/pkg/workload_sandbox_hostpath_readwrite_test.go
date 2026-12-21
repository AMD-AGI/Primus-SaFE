/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// readWriteSandbox is a sandbox in workspace ws1 with workspace storage off that asks for hostpath
// and lists readWrite, a JSON array, as the entries it mounts read-write.
func readWriteSandbox(readWrite string, hostpath ...string) *v1.Workload {
	w := sandboxWorkload(hostpath...)
	v1.SetAnnotation(w, v1.UseWorkspaceStorageAnnotation, "false")
	v1.SetAnnotation(w, v1.WorkloadHostPathReadWriteAnnotation, readWrite)
	return w
}

// TestValidateSandboxReadWriteHostPath verifies a sandbox may list as read-write only hostpath
// entries of its own that its workspace declares writable, only with workspace storage off, and
// only when no hostpath entry contains another, in an external workspace as in any other.
func TestValidateSandboxReadWriteHostPath(t *testing.T) {
	readOnly := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-ro"}, Spec: v1.WorkspaceSpec{
		Volumes: []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/models", HostPath: "/models",
			AccessMode: corev1.ReadOnlyMany}},
	}}
	userDirs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-home"}, Spec: v1.WorkspaceSpec{
		Volumes: []v1.WorkspaceVolume{
			{Id: 1, Type: v1.HOSTPATH, MountPath: "/home", HostPath: "/home", EnableUserDir: true},
			{Id: 2, Type: v1.HOSTPATH, MountPath: "/home/frozen", HostPath: "/home/frozen", AccessMode: corev1.ReadOnlyMany},
		},
	}}
	nested := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-nested"}, Spec: v1.WorkspaceSpec{
		Volumes: []v1.WorkspaceVolume{
			{Id: 1, Type: v1.HOSTPATH, MountPath: "/data", HostPath: "/data"},
			{Id: 2, Type: v1.HOSTPATH, MountPath: "/data/link", HostPath: "/data/link", AccessMode: corev1.ReadOnlyMany},
		},
	}}
	shared := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-shared"}, Spec: v1.WorkspaceSpec{
		Volumes: []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/apps", HostPath: "/apps",
			SharedPaths: []v1.WorkspaceSharedPath{{Path: "models", ReadOnly: true}, {Path: "cache"}}}},
	}}
	external := sandboxHostPathWorkspace()
	external.Name = "ws-ext"
	external.Labels = map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}
	inCluster := func(name, cluster, hostPath, subPath string) *v1.Workspace {
		return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Cluster: cluster,
			Volumes: []v1.WorkspaceVolume{{Id: 1, Type: v1.HOSTPATH, MountPath: "/m", HostPath: hostPath, SubPath: subPath}}}}
	}
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(sandboxHostPathWorkspace(), readOnly, external, userDirs, nested, shared,
			inCluster("ws-below", "c2", "/pool/team", ""), inCluster("ws-above", "c2", "/pool", ""),
			inCluster("ws-root", "c3", "/", ""), inCluster("ws-sub", "c3", "/srv", "export")).Build()}
	ctx := context.Background()

	for _, allowed := range []*v1.Workload{
		readWriteSandbox(`["/shared_nfs/tickets/t1"]`, "/shared_nfs/models", "/shared_nfs/tickets/t1"),
		readWriteSandbox(`["/shared_nfs/tickets/t1"]`, "/shared_nfs/models/", "/shared_nfs/tickets/t1/"),
		readWriteSandbox(`["/shared_nfs/a","/shared_nfs/b"]`, "/shared_nfs/a", "/shared_nfs/b"),
		readWriteSandbox(`["/shared_nfs"]`, "/shared_nfs"),
		readWriteSandbox(`[]`, "/shared_nfs", "/shared_nfs/models"),
		readWriteSandbox(`[]`),
	} {
		assert.NilError(t, v.validateSandbox(ctx, allowed, nil), "hostpath %v", allowed.Spec.Hostpath)
	}

	for _, c := range []struct {
		workload *v1.Workload
		want     string
	}{
		{readWriteSandbox(`/shared_nfs/a`, "/shared_nfs/a"), "must be a JSON array of paths"},
		{readWriteSandbox(`null`, "/shared_nfs/a"), "must be a JSON array of paths"},
		{readWriteSandbox(``, "/shared_nfs/a"), "must be a JSON array of paths"},
		{readWriteSandbox(``), "must be a JSON array of paths"},
		{readWriteSandbox(`["shared_nfs/a"]`, "/shared_nfs/a"), "must be a clean absolute path"},
		{readWriteSandbox(`["/shared_nfs/a/"]`, "/shared_nfs/a"), "must be a clean absolute path"},
		{readWriteSandbox(`["/shared_nfs/b"]`, "/shared_nfs/a"), "is not a hostpath entry of the sandbox"},
		{readWriteSandbox(`["/shared_nfs/a"]`), "is not a hostpath entry of the sandbox"},
		{readWriteSandbox(`["/shared_nfs/a/b"]`, "/shared_nfs/a", "/shared_nfs/a/b"), "/shared_nfs/a and /shared_nfs/a/b overlap"},
		{readWriteSandbox(`["/shared_nfs"]`, "/shared_nfs/models", "/shared_nfs"), "/shared_nfs and /shared_nfs/models overlap"},
		{readWriteSandbox(`["/etc"]`, "/etc"), "is not declared by workspace ws1"},
	} {
		assert.ErrorContains(t, v.validateSandbox(ctx, c.workload, nil), c.want)
	}

	storageOn := readWriteSandbox(`["/shared_nfs/a"]`, "/shared_nfs/a")
	v1.SetAnnotation(storageOn, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateSandbox(ctx, storageOn, nil), "only with workspace storage off")

	storageReadOnly := readWriteSandbox(`["/shared_nfs/a"]`, "/shared_nfs/a")
	v1.SetAnnotation(storageReadOnly, v1.WorkspaceStorageReadOnlyAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateSandbox(ctx, storageReadOnly, nil), "read-only workspace storage")

	declaredReadOnly := readWriteSandbox(`["/models/m1"]`, "/models/m1")
	declaredReadOnly.Spec.Workspace = "ws-ro"
	assert.ErrorContains(t, v.validateSandbox(ctx, declaredReadOnly, nil), "workspace ws-ro declares /models/m1 read-only")

	underUserDirs := readWriteSandbox(`["/home/export/t1"]`, "/home/export/t1")
	underUserDirs.Spec.Workspace = "ws-home"
	assert.ErrorContains(t, v.validateSandbox(ctx, underUserDirs, nil), "single writable hostpath volume without user directories")
	underReadOnlyInUserDirs := readWriteSandbox(`["/home/frozen/out"]`, "/home/frozen/out")
	underReadOnlyInUserDirs.Spec.Workspace = "ws-home"
	assert.ErrorContains(t, v.validateSandbox(ctx, underReadOnlyInUserDirs, nil), "single writable hostpath volume without user directories")
	underNestedVolume := readWriteSandbox(`["/data/link/x"]`, "/data/link/x")
	underNestedVolume.Spec.Workspace = "ws-nested"
	assert.ErrorContains(t, v.validateSandbox(ctx, underNestedVolume, nil), "single writable hostpath volume without user directories")
	besideNestedVolume := readWriteSandbox(`["/data/out"]`, "/data/out")
	besideNestedVolume.Spec.Workspace = "ws-nested"
	assert.NilError(t, v.validateSandbox(ctx, besideNestedVolume, nil))
	readOnlyUnderUserDirs := readWriteSandbox(`[]`, "/home/export/t1")
	readOnlyUnderUserDirs.Spec.Workspace = "ws-home"
	assert.NilError(t, v.validateSandbox(ctx, readOnlyUnderUserDirs, nil))

	// A read-only shared path of a volume, a path under it and a path that contains it.
	for _, path := range []string{"/apps/models", "/apps/models/m1", "/apps"} {
		underSharedReadOnly := readWriteSandbox(`["`+path+`"]`, path)
		underSharedReadOnly.Spec.Workspace = "ws-shared"
		assert.ErrorContains(t, v.validateSandbox(ctx, underSharedReadOnly, nil),
			"workspace ws-shared shares /apps/models read-only")
	}
	besideSharedReadOnly := readWriteSandbox(`["/apps/cache","/apps/tickets/t1"]`, "/apps/cache", "/apps/tickets/t1", "/apps/models")
	besideSharedReadOnly.Spec.Workspace = "ws-shared"
	assert.NilError(t, v.validateSandbox(ctx, besideSharedReadOnly, nil))

	inExternal := readWriteSandbox(`["/shared_nfs/a"]`, "/shared_nfs/a")
	inExternal.Spec.Workspace = "ws-ext"
	assert.NilError(t, v.validateSandbox(ctx, inExternal, nil))

	// The volume mounts a directory below its hostPath.
	underSubPath := readWriteSandbox(`["/srv/export/a"]`, "/srv/export/a")
	underSubPath.Spec.Workspace = "ws-sub"
	assert.ErrorContains(t, v.validateSandbox(ctx, underSubPath, nil), "single writable hostpath volume without user directories")

	// A workspace of the same cluster mounts a directory that contains the volume; a workspace of
	// another cluster that does (ws-root, for every case above) changes nothing.
	underOtherWorkspace := readWriteSandbox(`["/pool/team/a"]`, "/pool/team/a")
	underOtherWorkspace.Spec.Workspace = "ws-below"
	assert.ErrorContains(t, v.validateSandbox(ctx, underOtherWorkspace, nil),
		"workspace ws-above mounts /pool, which contains the volume /pool/team of /pool/team/a")
	readOnlyUnderOtherWorkspace := readWriteSandbox(`[]`, "/pool/team/a")
	readOnlyUnderOtherWorkspace.Spec.Workspace = "ws-below"
	assert.NilError(t, v.validateSandbox(ctx, readOnlyUnderOtherWorkspace, nil))

	// The entry contains the directory a workspace of the same cluster mounts; an entry beside
	// that directory, and the same entry mounted read-only, do not.
	aboveOtherWorkspace := readWriteSandbox(`["/pool"]`, "/pool")
	aboveOtherWorkspace.Spec.Workspace = "ws-above"
	assert.ErrorContains(t, v.validateSandbox(ctx, aboveOtherWorkspace, nil),
		"/pool reaches /pool/team, which workspace ws-below mounts")
	besideOtherWorkspace := readWriteSandbox(`["/pool/other"]`, "/pool/other")
	besideOtherWorkspace.Spec.Workspace = "ws-above"
	assert.NilError(t, v.validateSandbox(ctx, besideOtherWorkspace, nil))
	readOnlyAboveOtherWorkspace := readWriteSandbox(`[]`, "/pool")
	readOnlyAboveOtherWorkspace.Spec.Workspace = "ws-above"
	assert.NilError(t, v.validateSandbox(ctx, readOnlyAboveOtherWorkspace, nil))

	// Entries that contain one another stay allowed for a sandbox with no read-write entry.
	assert.NilError(t, v.validateSandbox(ctx, sandboxWorkload("/shared_nfs", "/shared_nfs/models"), nil))
}

// TestSandboxReadWriteHostPathIsImmutable verifies an update cannot add, change or remove the
// read-write hostpath annotation or turn workspace storage on beside it, and that an update which
// keeps it is not judged again.
func TestSandboxReadWriteHostPathIsImmutable(t *testing.T) {
	v := &WorkloadValidator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(sandboxHostPathWorkspace()).Build()}
	old := readWriteSandbox(`["/shared_nfs/a"]`, "/shared_nfs/a", "/shared_nfs/b")

	assert.NilError(t, v.validateImmutableFields(old.DeepCopy(), old))
	assert.NilError(t, v.validateSandbox(context.Background(), old.DeepCopy(), old))

	changed := readWriteSandbox(`["/shared_nfs/a","/shared_nfs/b"]`, "/shared_nfs/a", "/shared_nfs/b")
	assert.ErrorContains(t, v.validateImmutableFields(changed, old), "immutable")
	removed := old.DeepCopy()
	delete(removed.Annotations, v1.WorkloadHostPathReadWriteAnnotation)
	assert.ErrorContains(t, v.validateImmutableFields(removed, old), "immutable")
	added := readWriteSandbox(`["/shared_nfs/a"]`, "/shared_nfs/a", "/shared_nfs/b")
	assert.ErrorContains(t, v.validateImmutableFields(added, removed), "immutable")
	addedEmpty := readWriteSandbox(``, "/shared_nfs/a", "/shared_nfs/b")
	assert.ErrorContains(t, v.validateImmutableFields(addedEmpty, removed), "immutable")

	storageOn := old.DeepCopy()
	v1.SetAnnotation(storageOn, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	assert.ErrorContains(t, v.validateImmutableFields(storageOn, old), "immutable for a sandbox with a read-write hostpath")
	readOnly := sandboxWorkload("/shared_nfs/a")
	v1.SetAnnotation(readOnly, v1.UseWorkspaceStorageAnnotation, "false")
	readOnlyStorageOn := readOnly.DeepCopy()
	v1.SetAnnotation(readOnlyStorageOn, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	assert.NilError(t, v.validateImmutableFields(readOnlyStorageOn, readOnly))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func hostPathRootsWorkspace() *v1.Workspace {
	return &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, Type: v1.HOSTPATH, HostPath: "/shared_nfs"},
		{Id: 2, Type: v1.HOSTPATH, HostPath: "/shared_nfs/team/", Scopes: []v1.WorkspaceScope{v1.TrainScope}},
		{Id: 3, Type: v1.HOSTPATH, HostPath: "/apps", Scopes: []v1.WorkspaceScope{v1.SandboxScope}},
		{Id: 4, Type: v1.PFS, MountPath: "/mnt/ceph"},
		{Id: 5, Type: v1.HOSTPATH, HostPath: "  "},
	}}}
}

// The longest root declared for the scope wins; a root restricted to other scopes, a PFS volume
// and a blank root are not roots; "..", relative entries and look-alike prefixes are never under a
// root; a workload without a scope sees every root.
func TestDeclaredHostPathRoot(t *testing.T) {
	ws := hostPathRootsWorkspace()
	for _, c := range []struct {
		scope     v1.WorkspaceScope
		in        string
		root, sub string
	}{
		{v1.TrainScope, "/shared_nfs", "/shared_nfs", ""},
		{v1.TrainScope, "/shared_nfs/", "/shared_nfs", ""},
		{v1.TrainScope, "/shared_nfs//a/./b", "/shared_nfs", "a/b"},
		{v1.TrainScope, "/shared_nfs/team/x", "/shared_nfs/team", "x"},
		{v1.InferScope, "/shared_nfs/team/x", "/shared_nfs", "team/x"},
		{v1.TrainScope, "/apps/x", "", ""},
		{v1.SandboxScope, "/apps/x", "/apps", "x"},
		{"", "/apps/x", "/apps", "x"},
		{v1.TrainScope, "/mnt/ceph", "", ""},
		{v1.TrainScope, "/shared_nfs_other", "", ""},
		{v1.TrainScope, "/shared_nfs/../etc", "", ""},
		{v1.TrainScope, "/shared_nfs/a/..", "", ""},
		{v1.TrainScope, "shared_nfs/a", "", ""},
		{v1.TrainScope, "", "", ""},
		{v1.TrainScope, "/", "", ""},
	} {
		got := DeclaredHostPathRoot(ws, c.scope, c.in)
		assert.Equal(t, got.Root, c.root, "%s %q", c.scope, c.in)
		assert.Equal(t, got.Sub, c.sub, "%s %q", c.scope, c.in)
		assert.Equal(t, got.ReadOnly, false, "%s %q", c.scope, c.in)
	}

	assert.Equal(t, DeclaredHostPathRoot(nil, v1.TrainScope, "/shared_nfs"), DeclaredHostPath{})
	slash := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{{Type: v1.HOSTPATH, HostPath: "/"}}}}
	assert.Equal(t, DeclaredHostPathRoot(slash, v1.TrainScope, "/etc/x"), DeclaredHostPath{Root: "/", Sub: "etc/x"})
}

func TestUndeclaredHostPaths(t *testing.T) {
	ws := hostPathRootsWorkspace()
	got := UndeclaredHostPaths(ws, v1.TrainScope, []string{"/shared_nfs/a", "/etc", "/apps", "/shared_nfs/team"})
	assert.DeepEqual(t, got, []string{"/etc", "/apps"})
	assert.Assert(t, UndeclaredHostPaths(ws, v1.TrainScope, nil) == nil)
	assert.DeepEqual(t, UndeclaredHostPaths(nil, v1.TrainScope, []string{"/shared_nfs"}), []string{"/shared_nfs"})
}

// exposedPartWorkspace has a volume that shows only its subPath, read-only (hostpath-1), a volume
// with user directories (hostpath-2) and one with a subPath (hostpath-9), volumes whose subPath
// leaves hostPath (hostpath-3, -4), nested volumes with different access modes (hostpath-5 to -8),
// volumes whose hostPath has ".." or is relative (hostpath-10, -11), and volumes whose hostPath has
// a trailing or a leading space (hostpath-12, -13).
func exposedPartWorkspace() *v1.Workspace {
	return &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, Type: v1.HOSTPATH, HostPath: "/shared", SubPath: "teamA", AccessMode: corev1.ReadOnlyMany},
		{Id: 2, Type: v1.HOSTPATH, HostPath: "/home", EnableUserDir: true},
		{Id: 3, Type: v1.HOSTPATH, HostPath: "/bad", SubPath: "../etc"},
		{Id: 4, Type: v1.HOSTPATH, HostPath: "/abs", SubPath: "/etc"},
		{Id: 5, Type: v1.HOSTPATH, HostPath: "/data", AccessMode: corev1.ReadOnlyMany},
		{Id: 6, Type: v1.HOSTPATH, HostPath: "/data/rw", AccessMode: corev1.ReadWriteMany},
		{Id: 7, Type: v1.HOSTPATH, HostPath: "/models"},
		{Id: 8, Type: v1.HOSTPATH, HostPath: "/models/ro", AccessMode: corev1.ReadOnlyMany},
		{Id: 9, Type: v1.HOSTPATH, HostPath: "/nfs", SubPath: "site", EnableUserDir: true,
			AccessMode: corev1.ReadOnlyMany},
		{Id: 10, Type: v1.HOSTPATH, HostPath: "/var/run/../tmp"},
		{Id: 11, Type: v1.HOSTPATH, HostPath: "relative/dir"},
		{Id: 12, Type: v1.HOSTPATH, HostPath: "/srv/share "},
		{Id: 13, Type: v1.HOSTPATH, HostPath: " /srv/lead"},
	}}}
}

// A volume declares only what it mounts: hostPath joined with subPath, nothing for a subPath that
// leaves hostPath, and with user directories neither the volume's directory itself nor anything
// in or over its user directories. Each directory directly under a volume with user directories is
// a root of its own, so the kubelet keeps a symlink in it from reaching the user directories. An
// entry is read-only when every root declaring it is; a writable volume over or under a read-only
// one shows the entry writable already.
func TestDeclaredHostPathRootOnlyWhatTheVolumeShows(t *testing.T) {
	ws := exposedPartWorkspace()
	for _, c := range []struct {
		in   string
		want DeclaredHostPath
	}{
		{"/shared/teamA", DeclaredHostPath{Root: "/shared/teamA", ReadOnly: true}},
		{"/shared/teamA/x/", DeclaredHostPath{Root: "/shared/teamA", Sub: "x", ReadOnly: true}},
		{"/shared", DeclaredHostPath{}},
		{"/shared/teamB", DeclaredHostPath{}},
		{"/shared/teamAB", DeclaredHostPath{}},
		{"/home", DeclaredHostPath{}},
		{"/home/", DeclaredHostPath{}},
		{"/home/users", DeclaredHostPath{}},
		{"/home/users/u1", DeclaredHostPath{}},
		{"/home/users/u2/x", DeclaredHostPath{}},
		{"/home/models", DeclaredHostPath{Root: "/home/models"}},
		{"/home/hyperloom/runner-cache", DeclaredHostPath{Root: "/home/hyperloom", Sub: "runner-cache"}},
		{"/home/usersX/a", DeclaredHostPath{Root: "/home/usersX", Sub: "a"}},
		{"/nfs/site/models/m", DeclaredHostPath{Root: "/nfs/site/models", Sub: "m", ReadOnly: true}},
		{"/nfs/site", DeclaredHostPath{}},
		{"/nfs/site/users/u1", DeclaredHostPath{}},
		{"/nfs/other", DeclaredHostPath{}},
		{"/bad", DeclaredHostPath{}},
		// The node resolves /var/run/../tmp after following symlinks (to /tmp where /var/run links
		// to /run), so neither its lexical form nor anything else is declared for it.
		{"/var/tmp", DeclaredHostPath{}},
		{"/var/tmp/x", DeclaredHostPath{}},
		{"/tmp", DeclaredHostPath{}},
		{"/relative/dir", DeclaredHostPath{}},
		// A hostPath is used as the volume mounts it: "/srv/share " is not "/srv/share", and
		// " /srv/lead" is not absolute.
		{"/srv/share/secret", DeclaredHostPath{}},
		{"/srv/share", DeclaredHostPath{}},
		{"/srv/share /x", DeclaredHostPath{Root: "/srv/share ", Sub: "x"}},
		{"/srv/lead", DeclaredHostPath{}},
		{"/etc", DeclaredHostPath{}},
		{"/abs/etc", DeclaredHostPath{}},
		{"/data/x", DeclaredHostPath{Root: "/data", Sub: "x", ReadOnly: true}},
		{"/data/rw/x", DeclaredHostPath{Root: "/data/rw", Sub: "x"}},
		{"/models/x", DeclaredHostPath{Root: "/models", Sub: "x"}},
		{"/models/ro/x", DeclaredHostPath{Root: "/models/ro", Sub: "x"}},
	} {
		assert.Equal(t, DeclaredHostPathRoot(ws, v1.TrainScope, c.in), c.want, c.in)
	}
	roots := DeclaredHostPathRoots(ws, v1.TrainScope)
	assert.DeepEqual(t, roots, []HostPathRoot{
		{Path: "/shared/teamA", ReadOnly: true},
		{Path: "/home", UserDirs: true},
		{Path: "/data", ReadOnly: true},
		{Path: "/data/rw"},
		{Path: "/models"},
		{Path: "/models/ro", ReadOnly: true},
		{Path: "/nfs/site", ReadOnly: true, UserDirs: true},
		{Path: "/srv/share "},
	})
	assert.Equal(t, roots[0].String(), "/shared/teamA")
	assert.Equal(t, roots[1].String(), "/home/* but /home/users")
	assert.DeepEqual(t, UndeclaredHostPaths(ws, v1.TrainScope,
		[]string{"/shared/teamA/x", "/shared/teamB", "/home/users/u1", "/home/models"}),
		[]string{"/shared/teamB", "/home/users/u1"})

	// Two volumes with the same root: writable when either is.
	same := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, Type: v1.HOSTPATH, HostPath: "/same", AccessMode: corev1.ReadOnlyMany},
		{Id: 2, Type: v1.HOSTPATH, HostPath: "/same/"},
	}}}
	assert.Equal(t, DeclaredHostPathRoot(same, v1.TrainScope, "/same/x"), DeclaredHostPath{Root: "/same", Sub: "x"})
	same.Spec.Volumes[1].Scopes = []v1.WorkspaceScope{v1.InferScope}
	assert.Equal(t, DeclaredHostPathRoot(same, v1.TrainScope, "/same/x"),
		DeclaredHostPath{Root: "/same", Sub: "x", ReadOnly: true})
}

// HostPathVolumeRoot, which external Pods are held to, is the volume's hostPath whatever the
// volume declares below it, so every declared entry lies under one.
func TestHostPathVolumeRoot(t *testing.T) {
	ws := exposedPartWorkspace()
	for _, c := range []struct{ in, root, sub string }{
		{"/shared/teamB", "/shared", "teamB"},
		{"/shared/teamA", "/shared", "teamA"},
		{"/home/users/u1", "/home", "users/u1"},
		{"/home/", "/home", ""},
		{"/data/rw", "/data/rw", ""},
		{"/data/rw/x", "/data/rw", "x"},
		{"/etc", "", ""},
		{"/home/../etc", "", ""},
		{"home/x", "", ""},
		// The volumes and hostPaths DeclaredHostPathRoots takes: "/srv/share " as written, none
		// for " /srv/lead" or "/var/run/../tmp".
		{"/srv/share /x", "/srv/share ", "x"},
		{"/srv/share/x", "", ""},
		{"/srv/lead/x", "", ""},
		{"/var/tmp/x", "", ""},
	} {
		root, sub := HostPathVolumeRoot(ws, v1.TrainScope, c.in)
		assert.Equal(t, root, c.root, c.in)
		assert.Equal(t, sub, c.sub, c.in)
	}
	root, sub := HostPathVolumeRoot(nil, v1.TrainScope, "/home")
	assert.Equal(t, root+sub, "")
}

// A sandbox may mount an entry read-write when one writable volume without user directories
// declares it for sandboxes, every hostpath volume of the workspace that contains the entry
// gives it that volume's directory as its root, no volume shows a workload a directory above that
// root, and the entry contains no directory of another volume and none of a volume's user
// directories. The hostPath of a volume counts whatever its subPath.
func TestSandboxReadWriteHostPath(t *testing.T) {
	ws := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, Type: v1.HOSTPATH, HostPath: "/home", EnableUserDir: true},
		{Id: 2, Type: v1.HOSTPATH, HostPath: "/home/team"},
		{Id: 3, Type: v1.HOSTPATH, HostPath: "/apps"},
		{Id: 4, Type: v1.HOSTPATH, HostPath: "/home/frozen", AccessMode: corev1.ReadOnlyMany},
		{Id: 5, Type: v1.HOSTPATH, HostPath: "/apps/frozen", AccessMode: corev1.ReadOnlyMany},
		{Id: 6, Type: v1.HOSTPATH, HostPath: "/apps/nested"},
		{Id: 7, Type: v1.HOSTPATH, HostPath: "/scratch/a"},
		{Id: 8, Type: v1.HOSTPATH, HostPath: "/scratch", Scopes: []v1.WorkspaceScope{v1.TrainScope}},
		{Id: 9, Type: v1.HOSTPATH, HostPath: "/models", AccessMode: corev1.ReadOnlyMany},
		{Id: 10, Type: v1.HOSTPATH, HostPath: "/train", Scopes: []v1.WorkspaceScope{v1.TrainScope}},
		{Id: 11, Type: v1.HOSTPATH, HostPath: "/home/users/u1/out"},
		{Id: 12, Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "export"},
		{Id: 13, Type: v1.HOSTPATH, HostPath: "/flat/", SubPath: "."},
		{Id: 14, Type: v1.HOSTPATH, HostPath: "/lake", SubPath: "raw", Scopes: []v1.WorkspaceScope{v1.TrainScope}},
		{Id: 15, Type: v1.HOSTPATH, HostPath: "/lake/team"},
		{Id: 16, Type: v1.HOSTPATH, HostPath: "/mix"},
		{Id: 17, Type: v1.HOSTPATH, HostPath: "/mix/team", EnableUserDir: true},
		{Id: 18, Type: v1.HOSTPATH, HostPath: "/tank", SubPath: "../x", Scopes: []v1.WorkspaceScope{v1.TrainScope}},
		{Id: 19, Type: v1.HOSTPATH, HostPath: "/tank/team"},
		{Id: 20, Type: v1.HOSTPATH, HostPath: "/vault"},
		{Id: 21, Type: v1.HOSTPATH, HostPath: "/vault/in", SubPath: "../x"},
		{Id: 22, Type: v1.HOSTPATH, HostPath: "/depot"},
		{Id: 23, Type: v1.HOSTPATH, HostPath: "/depot", SubPath: "export", EnableUserDir: true},
		{Id: 24, Type: v1.HOSTPATH, HostPath: "/silo"},
		{Id: 25, Type: v1.HOSTPATH, HostPath: "/silo", SubPath: "../x", EnableUserDir: true},
	}}}
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"/apps/a", true},
		{"/flat", true},
		// The entry contains the directory of another volume.
		{"/apps", false},
		// A volume with user directories mounts a directory above the entry's root.
		{"/home/team", false},
		{"/home/team/a", false},
		// The hostPath of a volume with a subPath lies above the entry's root.
		{"/lake/team", false},
		{"/lake/team/a", false},
		// The entry is the directory of a volume with user directories, which contains them.
		{"/mix/team", false},
		{"/mix/other", true},
		// The hostPath of a volume with a subPath that declares nothing lies above the entry's
		// root, or inside the entry.
		{"/tank/team", false},
		{"/tank/team/a", false},
		{"/vault", false},
		{"/vault/a", true},
		// Only a volume with user directories declares the entry writable.
		{"/home/export", false},
		{"/home/export/a", false},
		{"/home/frozen/out", false},
		{"/home/users/u1", false},
		// Another volume contains the entry's root, or lies between the root and the entry.
		{"/apps/frozen/out", false},
		{"/apps/nested/out", false},
		{"/scratch/a/x", false},
		// A volume inside a user directory, which the user's workloads mount.
		{"/home/users/u1/out", false},
		{"/home/users/u1/out/x", false},
		// The user directories of a volume with a subPath lie under the directory it mounts and
		// under its hostPath, whatever the subPath.
		{"/depot/data", true},
		{"/depot/users", false},
		{"/depot/users/u1", false},
		{"/depot/export/users/u1", false},
		{"/silo/data", true},
		{"/silo/users/u1", false},
		// The volume mounts a directory below its hostPath.
		{"/pool/export", false},
		{"/pool/export/a", false},
		{"/flat/a", true},
		{"/models/m", false},
		{"/train/x", false},
		{"/etc", false},
		{"/apps/../etc", false},
		{"apps/a", false},
	} {
		assert.Equal(t, SandboxReadWriteHostPath(ws, c.in), c.want, c.in)
	}
	assert.Equal(t, SandboxReadWriteHostPath(nil, "/apps/a"), false)
}

// A sandbox mounts no entry read-write that is a read-only shared path of a hostpath volume of the
// workspace, lies under one or contains one. A shared path that is not read-only, and a directory
// beside a read-only one, change nothing.
func TestSandboxReadWriteHostPathAndReadOnlySharedPaths(t *testing.T) {
	ws := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, Type: v1.HOSTPATH, HostPath: "/apps", SharedPaths: []v1.WorkspaceSharedPath{
			{Path: "models", ReadOnly: true}, {Path: "cache"}, {Path: "sets/frozen", ReadOnly: true},
		}},
		{Id: 2, Type: v1.HOSTPATH, HostPath: "/data"},
		{Id: 3, Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "export", Scopes: []v1.WorkspaceScope{v1.TrainScope},
			SharedPaths: []v1.WorkspaceSharedPath{{Path: "ref", ReadOnly: true}}},
	}}}
	for _, c := range []struct {
		in     string
		shared string
		want   bool
	}{
		{"/apps/models", "/apps/models", false},
		{"/apps/models/m1", "/apps/models", false},
		{"/apps/sets/frozen/x", "/apps/sets/frozen", false},
		// The entry contains a read-only shared path.
		{"/apps", "/apps/models", false},
		{"/apps/sets", "/apps/sets/frozen", false},
		{"/apps/cache", "", true},
		{"/apps/cache/x", "", true},
		{"/apps/modelsx", "", true},
		{"/apps/sets/open", "", true},
		{"/apps/tickets/t1", "", true},
		{"/data", "", true},
		// A volume of another scope shares the directory read-only.
		{"/pool/export/ref/a", "/pool/export/ref", false},
	} {
		assert.Equal(t, ReadOnlySharedPathOverlapping(ws, c.in), c.shared, c.in)
		assert.Equal(t, SandboxReadWriteHostPath(ws, c.in), c.want, c.in)
	}
	assert.Equal(t, ReadOnlySharedPathOverlapping(nil, "/apps/models"), "")
}

// A hostpath volume of a workspace of the cluster lies above a directory when it mounts a directory
// that contains it, or when its hostPath does, whatever its subPath: not the directory itself, one
// inside it, a look-alike name, a volume of another type, or a volume of another cluster.
func TestHostPathVolumeAbove(t *testing.T) {
	workspace := func(name, cluster string, vols ...v1.WorkspaceVolume) v1.Workspace {
		ws := v1.Workspace{Spec: v1.WorkspaceSpec{Cluster: cluster, Volumes: vols}}
		ws.Name = name
		return ws
	}
	workspaces := []v1.Workspace{
		workspace("own", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team"}),
		workspace("same", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team/a"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/tea"},
			v1.WorkspaceVolume{Type: v1.PFS, MountPath: "/pool"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/opt", SubPath: "other"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team", SubPath: "a"}),
		workspace("elsewhere", "c2", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool"}),
	}
	name, above := HostPathVolumeAbove(workspaces, "c1", "/pool/team")
	assert.Equal(t, name+" "+above, " ")

	scoped := workspace("scoped", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/srv", SubPath: "pool",
		Scopes: []v1.WorkspaceScope{v1.TrainScope}, RequiresPrivilegedGrant: true})
	name, above = HostPathVolumeAbove(append(workspaces, scoped), "c1", "/srv/pool/team")
	assert.Equal(t, name+" "+above, "scoped /srv/pool")
	name, above = HostPathVolumeAbove(workspaces, "c2", "/pool/team")
	assert.Equal(t, name+" "+above, "elsewhere /pool")
	sub := workspace("sub", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "export"})
	name, above = HostPathVolumeAbove(append(workspaces, sub), "c1", "/pool/team")
	assert.Equal(t, name+" "+above, "sub /pool")
	escaping := workspace("escaping", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "../x"})
	name, above = HostPathVolumeAbove(append(workspaces, escaping), "c1", "/pool/team")
	assert.Equal(t, name+" "+above, "escaping /pool")
	name, above = HostPathVolumeAbove([]v1.Workspace{workspace("all", "c1",
		v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/"})}, "c1", "/pool")
	assert.Equal(t, name+" "+above, "all /")
}

// A hostpath volume of a workspace of the cluster lies inside an entry when a directory it mounts,
// or its hostPath, lies under the entry, and reaches it with its user directories when they
// overlap the entry: not a volume of the entry's own directory, one above it, a look-alike name, a
// volume of another type, or a volume of another cluster.
func TestHostPathVolumeInside(t *testing.T) {
	workspace := func(name, cluster string, vols ...v1.WorkspaceVolume) v1.Workspace {
		ws := v1.Workspace{Spec: v1.WorkspaceSpec{Cluster: cluster, Volumes: vols}}
		ws.Name = name
		return ws
	}
	workspaces := []v1.Workspace{
		workspace("own", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool"}),
		workspace("same", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/"},
			v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/poolx/team"},
			v1.WorkspaceVolume{Type: v1.PFS, MountPath: "/pool/team"}),
		workspace("elsewhere", "c2", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team"}),
	}
	name, inside := HostPathVolumeInside(workspaces, "c1", "/pool")
	assert.Equal(t, name+" "+inside, " ")
	name, inside = HostPathVolumeInside(workspaces, "c2", "/pool")
	assert.Equal(t, name+" "+inside, "elsewhere /pool/team")

	inner := workspace("inner", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/team",
		Scopes: []v1.WorkspaceScope{v1.TrainScope}, RequiresPrivilegedGrant: true})
	name, inside = HostPathVolumeInside(append(workspaces, inner), "c1", "/pool")
	assert.Equal(t, name+" "+inside, "inner /pool/team")
	name, inside = HostPathVolumeInside(append(workspaces, inner), "c1", "/pool/team/a")
	assert.Equal(t, name+" "+inside, " ")
	sub := workspace("sub", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "export"})
	name, inside = HostPathVolumeInside(append(workspaces, sub), "c1", "/pool")
	assert.Equal(t, name+" "+inside, "sub /pool/export")
	escaping := workspace("escaping", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool/in", SubPath: "../x"})
	name, inside = HostPathVolumeInside(append(workspaces, escaping), "c1", "/pool")
	assert.Equal(t, name+" "+inside, "escaping /pool/in")

	home := workspace("home", "c1", v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", EnableUserDir: true})
	for entry, want := range map[string]string{
		"/pool":          "home /pool/users",
		"/pool/users":    "home /pool/users",
		"/pool/users/u1": "home /pool/users",
		"/pool/other":    " ",
	} {
		name, inside = HostPathVolumeInside(append(workspaces, home), "c1", entry)
		assert.Equal(t, name+" "+inside, want, entry)
	}

	// The user directories of a volume with a subPath lie under the directory it mounts and under
	// its hostPath, whatever the subPath.
	subHome := workspace("subhome", "c1",
		v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "export", EnableUserDir: true})
	escapingHome := workspace("escapinghome", "c1",
		v1.WorkspaceVolume{Type: v1.HOSTPATH, HostPath: "/pool", SubPath: "../x", EnableUserDir: true})
	for entry, want := range map[string]string{
		"/pool/export/users/u1": "subhome /pool/export/users",
		"/pool/users":           "subhome /pool/users",
		"/pool/users/u1":        "subhome /pool/users",
		"/pool/export/other":    " ",
		"/pool/other":           " ",
	} {
		name, inside = HostPathVolumeInside(append(workspaces, subHome), "c1", entry)
		assert.Equal(t, name+" "+inside, want, entry)
	}
	name, inside = HostPathVolumeInside(append(workspaces, escapingHome), "c1", "/pool/users/u1")
	assert.Equal(t, name+" "+inside, "escapinghome /pool/users")
	name, inside = HostPathVolumeInside(append(workspaces, escapingHome), "c1", "/pool/other")
	assert.Equal(t, name+" "+inside, " ")
}

// Two paths overlap when they are the same directory or one lies under the other; a sibling whose
// name starts with another path does not. OverlappingHostPaths finds such a pair in any order.
func TestOverlappingHostPaths(t *testing.T) {
	assert.Equal(t, HostPathsOverlap("/a", "/a"), true)
	assert.Equal(t, HostPathsOverlap("/a", "/a/b"), true)
	assert.Equal(t, HostPathsOverlap("/a/b", "/a"), true)
	assert.Equal(t, HostPathsOverlap("/", "/a"), true)
	assert.Equal(t, HostPathsOverlap("/a", "/a-b"), false)
	assert.Equal(t, HostPathsOverlap("/a/b", "/a/c"), false)

	for _, paths := range [][]string{
		nil,
		{"/a"},
		{"/a", "/b", "/a-b", "/a.b", "/ab"},
		{"/a/b", "/a/c", "/a-b/c", "/b/a"},
	} {
		_, _, ok := OverlappingHostPaths(paths)
		assert.Equal(t, ok, false, "%v", paths)
	}
	for _, c := range []struct {
		paths []string
		a, b  string
	}{
		{[]string{"/a", "/a"}, "/a", "/a"},
		{[]string{"/a/b", "/x", "/a"}, "/a", "/a/b"},
		{[]string{"/a", "/a-b", "/a.b", "/a/b"}, "/a", "/a/b"},
		{[]string{"/x/y/z", "/b", "/x/y"}, "/x/y", "/x/y/z"},
		{[]string{"/b", "/", "/a"}, "/", "/a"},
	} {
		a, b, ok := OverlappingHostPaths(c.paths)
		assert.Equal(t, ok, true, "%v", c.paths)
		assert.Equal(t, a, c.a, "%v", c.paths)
		assert.Equal(t, b, c.b, "%v", c.paths)
	}
}

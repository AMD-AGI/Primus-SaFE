/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"path/filepath"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// HostPathRoot is the node directory below which a hostpath volume of a workspace declares host
// paths for spec.hostpath.
type HostPathRoot struct {
	// Path is the volume's hostPath joined with its subPath: the directory the volume mounts.
	Path string
	// ReadOnly is set when the volume is mounted read-only (accessMode ReadOnlyMany).
	ReadOnly bool
	// UserDirs is set for a volume with enableUserDir. Such a volume declares neither Path itself
	// nor its user directories (Path/users and below), only the other directories directly under
	// Path, each a root of its own; see DeclaredHostPathRoot.
	UserDirs bool
}

// String names the root in a message: "/shared/teamA", or "/shared_nfs/* but /shared_nfs/users".
func (r HostPathRoot) String() string {
	if r.UserDirs {
		return filepath.Join(r.Path, "*") + " but " + filepath.Join(r.Path, v1.UserDirsPath)
	}
	return r.Path
}

// DeclaredHostPathRoots returns what the hostpath volumes of the workspace that are mounted into
// workloads of the given scope declare for spec.hostpath: for each volume, the directory it mounts
// (hostPath joined with subPath, not the rest of hostPath), read-only when the volume is.
//
// A volume with enableUserDir shows each workload its own user directory there, so it keeps the
// user directories out of what it declares (HostPathRoot.UserDirs).
//
// A volume with requiresPrivilegedGrant declares nothing, whoever creates the workload: it is
// mounted only into workloads whose creator holds the workload/privileged grant, which may name any
// node path anyway.
//
// The hostPath is taken exactly as the volume mounts it, only cleaned, which does not change the
// directory a path without ".." names: it is not trimmed ("/srv/share " is another directory than
// "/srv/share"), and a volume whose hostPath is not absolute or has a ".." element, or whose subPath
// is absolute or has one, declares nothing. The node resolves ".." after following symlinks, not
// lexically (where /var/run links to /run, /var/run/../tmp is /tmp, not /var/tmp), so cleaning such
// a path could declare a directory the volume does not mount; the kubelet refuses it anyway.
func DeclaredHostPathRoots(workspace *v1.Workspace, scope v1.WorkspaceScope) []HostPathRoot {
	if workspace == nil {
		return nil
	}
	var roots []HostPathRoot
	for _, vol := range workspace.Spec.Volumes {
		// A volume that requires the workload/privileged grant declares nothing: an entry under it
		// needs the grant like any other undeclared node path.
		if !vol.AppliesToScope(scope) || vol.RequiresPrivilegedGrant {
			continue
		}
		if root, ok := volumeHostPathRoot(vol); ok {
			roots = append(roots, root)
		}
	}
	return roots
}

// volumeHostPathRoot returns the directory a hostpath volume mounts as a HostPathRoot, and false
// for a volume of another type or one whose hostPath or subPath declares nothing
// (DeclaredHostPathRoots).
func volumeHostPathRoot(vol v1.WorkspaceVolume) (HostPathRoot, bool) {
	if vol.Type != v1.HOSTPATH || !filepath.IsAbs(vol.HostPath) || hasDotDot(vol.HostPath) ||
		filepath.IsAbs(vol.SubPath) || hasDotDot(vol.SubPath) {
		return HostPathRoot{}, false
	}
	return HostPathRoot{
		Path:     filepath.Join(vol.HostPath, vol.SubPath),
		ReadOnly: vol.AccessMode == corev1.ReadOnlyMany,
		UserDirs: vol.EnableUserDir,
	}, true
}

// volumeHostPathDirs returns the directories a hostpath volume can show a workload: the directory
// it mounts (volumeHostPathRoot), when its subPath names one, and its hostPath, which a Pod on
// external nodes mounts whole, whatever the subPath. It returns nil for a volume of another type
// and for one whose hostPath is not absolute or has a ".." element.
func volumeHostPathDirs(vol v1.WorkspaceVolume) []string {
	if vol.Type != v1.HOSTPATH || !filepath.IsAbs(vol.HostPath) || hasDotDot(vol.HostPath) {
		return nil
	}
	hostPath := filepath.Clean(vol.HostPath)
	if root, ok := volumeHostPathRoot(vol); ok && root.Path != hostPath {
		return []string{root.Path, hostPath}
	}
	return []string{hostPath}
}

// volumeUserDirs returns the user directories (v1.UserDirsPath) of a hostpath volume with
// enableUserDir: one under each directory the volume can show a workload (volumeHostPathDirs), so
// under the directory it mounts and under its hostPath, where a Pod on external nodes that mounts
// the hostPath whole has its user directory. It returns nil for a volume without enableUserDir.
func volumeUserDirs(vol v1.WorkspaceVolume) []string {
	if !vol.EnableUserDir {
		return nil
	}
	var users []string
	for _, dir := range volumeHostPathDirs(vol) {
		users = append(users, filepath.Join(dir, v1.UserDirsPath))
	}
	return users
}

// DeclaredHostPath is where a spec.hostpath entry lies among the host paths its workspace declares.
type DeclaredHostPath struct {
	// Root is the directory to mount for the entry, "" when the workspace does not declare it: the
	// longest root that contains the entry, where the root of a volume with user directories is the
	// directory directly under the volume's that the entry is in.
	Root string
	// Sub is the entry's path below Root, "" for Root itself.
	Sub string
	// ReadOnly is set when every volume that declares the entry is read-only, so that no volume of
	// the workspace shows the entry to the workload writable.
	ReadOnly bool
}

// DeclaredHostPathRoot returns where hostpath lies among what the workspace declares for workloads
// of the given scope (DeclaredHostPathRoots). The root is empty for a relative entry, an entry
// with a ".." element, an undeclared entry, or a nil workspace.
//
// The check is lexical: a symlink below the root can still point anywhere on the node. A caller
// that mounts the entry must mount the root and reach the entry through subPath, which the kubelet
// resolves inside the root and refuses when it escapes it, and must mount it read-only when
// ReadOnly is set. That is also why a volume with user directories gives each directory under it a
// root of its own: a symlink written into one cannot lead a later mount into the user directories.
func DeclaredHostPathRoot(workspace *v1.Workspace, scope v1.WorkspaceScope, hostpath string) DeclaredHostPath {
	if !filepath.IsAbs(hostpath) || hasDotDot(hostpath) {
		return DeclaredHostPath{}
	}
	cleaned := filepath.Clean(hostpath)
	var declared DeclaredHostPath
	writable := false
	for _, root := range DeclaredHostPathRoots(workspace, scope) {
		path, ok := rootFor(root, cleaned)
		if !ok {
			continue
		}
		writable = writable || !root.ReadOnly
		if len(path) > len(declared.Root) {
			declared.Root = path
		}
	}
	if declared.Root == "" {
		return DeclaredHostPath{}
	}
	declared.Sub = strings.TrimPrefix(strings.TrimPrefix(cleaned, declared.Root), "/")
	declared.ReadOnly = !writable
	return declared
}

// SandboxReadWriteHostPath reports whether a sandbox may mount the hostpath entry read-write: a
// volume that is writable, has no user directories and mounts its hostPath itself (no subPath)
// declares the entry for sandboxes with its own directory as the root, and every hostpath volume
// of the workspace that contains the entry, whatever its scope, gives it that same root, and the
// entry overlaps neither the user directories of a volume nor a read-only shared path of one
// (ReadOnlySharedPathOverlapping). No volume of the workspace shows a workload a directory above
// that root (volumeHostPathDirs), and the entry contains no such directory of another volume. The
// mount source is then the hostPath of a volume that no workload of the workspace can replace by a
// symlink, and a sandbox that writes the entry can replace the directory of no volume and reaches
// no user directory. HostPathVolumeAbove and HostPathVolumeInside answer the same for the other
// workspaces.
func SandboxReadWriteHostPath(workspace *v1.Workspace, hostpath string) bool {
	declared := DeclaredHostPathRoot(workspace, v1.SandboxScope, hostpath)
	if declared.Root == "" || declared.ReadOnly || ReadOnlySharedPathOverlapping(workspace, hostpath) != "" {
		return false
	}
	cleaned := filepath.Clean(hostpath)
	writable := false
	for _, vol := range workspace.Spec.Volumes {
		for _, dir := range volumeHostPathDirs(vol) {
			// A workload that writes the entry could replace a directory of a volume inside it.
			if _, inside := below(cleaned, dir); inside && dir != cleaned {
				return false
			}
			// The volume shows a workload a directory above the entry's root.
			if _, contains := below(dir, declared.Root); contains && dir != declared.Root {
				return false
			}
		}
		// The user directories of the volume are mounted into the workloads of their users.
		for _, users := range volumeUserDirs(vol) {
			if HostPathsOverlap(users, cleaned) {
				return false
			}
		}
		root, ok := volumeHostPathRoot(vol)
		if !ok {
			continue
		}
		path, ok := rootFor(root, cleaned)
		if !ok {
			continue
		}
		if path != declared.Root {
			return false
		}
		writable = writable || (!root.ReadOnly && !root.UserDirs && root.Path == filepath.Clean(vol.HostPath) &&
			vol.AppliesToScope(v1.SandboxScope) && !vol.RequiresPrivilegedGrant)
	}
	return writable
}

// ReadOnlySharedPathOverlapping returns the node directory of a read-only shared path
// (sharedPaths[].readOnly) of a hostpath volume of the workspace, whatever its scope, that is the
// hostpath entry, lies under it or contains it, and "" when there is none. Mounting such an entry
// read-write would show the workload the shared directory writable.
func ReadOnlySharedPathOverlapping(workspace *v1.Workspace, hostpath string) string {
	if workspace == nil || !filepath.IsAbs(hostpath) || hasDotDot(hostpath) {
		return ""
	}
	cleaned := filepath.Clean(hostpath)
	for _, vol := range workspace.Spec.Volumes {
		root, ok := volumeHostPathRoot(vol)
		if !ok {
			continue
		}
		for _, shared := range vol.SharedPaths {
			dir := filepath.Join(root.Path, shared.Path)
			if shared.ReadOnly && HostPathsOverlap(dir, cleaned) {
				return dir
			}
		}
	}
	return ""
}

// HostPathVolumeAbove returns the name of a workspace of the cluster with a hostpath volume,
// whatever its scope, that can show a workload a directory (volumeHostPathDirs) containing the
// clean absolute path dir without being dir, and that directory. Both are "" when there is none. A
// workload that mounts such a volume can replace dir, or a directory on the way to it, by a symlink.
func HostPathVolumeAbove(workspaces []v1.Workspace, cluster, dir string) (string, string) {
	for _, workspace := range workspaces {
		if workspace.Spec.Cluster != cluster {
			continue
		}
		for _, vol := range workspace.Spec.Volumes {
			for _, above := range volumeHostPathDirs(vol) {
				if _, contains := below(above, dir); contains && above != dir {
					return workspace.Name, above
				}
			}
		}
	}
	return "", ""
}

// HostPathVolumeInside returns the name of a workspace of the cluster with a hostpath volume,
// whatever its scope, that can show a workload a directory (volumeHostPathDirs) inside the clean
// absolute path entry without being entry, or whose user directories overlap entry, and that
// directory. Both are "" when there is none. A workload that writes entry can replace such a
// directory by a symlink, or reaches the user directories.
func HostPathVolumeInside(workspaces []v1.Workspace, cluster, entry string) (string, string) {
	for _, workspace := range workspaces {
		if workspace.Spec.Cluster != cluster {
			continue
		}
		for _, vol := range workspace.Spec.Volumes {
			for _, dir := range volumeHostPathDirs(vol) {
				if _, inside := below(entry, dir); inside && dir != entry {
					return workspace.Name, dir
				}
			}
			for _, users := range volumeUserDirs(vol) {
				if HostPathsOverlap(users, entry) {
					return workspace.Name, users
				}
			}
		}
	}
	return "", ""
}

// rootFor returns the directory of root to mount for the clean absolute path, and whether root
// declares the path at all.
func rootFor(root HostPathRoot, cleaned string) (string, bool) {
	sub, ok := below(root.Path, cleaned)
	if !ok {
		return "", false
	}
	if !root.UserDirs {
		return root.Path, true
	}
	first, _, _ := strings.Cut(sub, "/")
	if first == "" || first == v1.UserDirsPath {
		return "", false
	}
	return filepath.Join(root.Path, first), true
}

// below reports whether the clean absolute path is root or lies under it, and the path below it.
func below(root, cleaned string) (string, bool) {
	switch {
	case cleaned == root:
		return "", true
	case root == "/":
		return strings.TrimPrefix(cleaned, "/"), true
	case strings.HasPrefix(cleaned, root+"/"):
		return strings.TrimPrefix(cleaned, root+"/"), true
	}
	return "", false
}

// HostPathsOverlap reports whether two clean absolute paths are the same directory or one lies
// under the other.
func HostPathsOverlap(a, b string) bool {
	if _, ok := below(a, b); ok {
		return true
	}
	_, ok := below(b, a)
	return ok
}

// UndeclaredHostPaths returns the entries of hostpaths that the workspace does not declare for
// workloads of the given scope (DeclaredHostPathRoot), and the entries that reach a volume with
// requiresPrivilegedGrant (PrivilegedVolumeOverlapping) even when another volume declares them.
// Mounting such an entry gives a workload a node path nobody declared for its every user.
func UndeclaredHostPaths(workspace *v1.Workspace, scope v1.WorkspaceScope, hostpaths []string) []string {
	var undeclared []string
	for _, hostpath := range hostpaths {
		if DeclaredHostPathRoot(workspace, scope, hostpath).Root == "" ||
			PrivilegedVolumeOverlapping(workspace, hostpath) != nil {
			undeclared = append(undeclared, hostpath)
		}
	}
	return undeclared
}

// OverlappingHostPaths returns two of the clean absolute paths that are the same directory or lie
// one under the other, the containing one first, and whether there is such a pair.
func OverlappingHostPaths(paths []string) (string, string, bool) {
	// With '/' ordered before every other byte, a path is followed directly by the paths under it.
	key := func(p string) string { return strings.ReplaceAll(p, "/", "\x00") }
	sorted := append([]string(nil), paths...)
	sort.Slice(sorted, func(i, j int) bool { return key(sorted[i]) < key(sorted[j]) })
	for i := 1; i < len(sorted); i++ {
		if HostPathsOverlap(sorted[i-1], sorted[i]) {
			return sorted[i-1], sorted[i], true
		}
	}
	return "", "", false
}

// HostPathVolumeRoot returns the longest hostPath of a hostpath volume of the workspace mounted
// into workloads of the given scope that lexically contains hostpath, whatever part of it the
// volume declares, and the path below it ("" when hostpath is that hostPath itself). It takes the
// same volumes, and their hostPath the same way, as DeclaredHostPathRoots, so every declared entry
// lies under one; it also takes the volumes with requiresPrivilegedGrant, which declare nothing, so
// an external Pod is held to their hostPath as a whole as well. It returns an empty root for a
// relative entry, an entry with a ".." element, an entry under no such hostPath, or a nil
// workspace. An external Pod, which cannot use subPath, is held to it.
func HostPathVolumeRoot(workspace *v1.Workspace, scope v1.WorkspaceScope, hostpath string) (string, string) {
	if workspace == nil || !filepath.IsAbs(hostpath) || hasDotDot(hostpath) {
		return "", ""
	}
	cleaned := filepath.Clean(hostpath)
	best, bestSub := "", ""
	for _, vol := range workspace.Spec.Volumes {
		if vol.Type != v1.HOSTPATH || !vol.AppliesToScope(scope) ||
			!filepath.IsAbs(vol.HostPath) || hasDotDot(vol.HostPath) {
			continue
		}
		root := filepath.Clean(vol.HostPath)
		if sub, ok := below(root, cleaned); ok && len(root) > len(best) {
			best, bestSub = root, sub
		}
	}
	return best, bestSub
}

// hasDotDot reports whether a slash-separated path has a ".." element.
func hasDotDot(path string) bool {
	for _, elem := range strings.Split(path, "/") {
		if elem == ".." {
			return true
		}
	}
	return false
}

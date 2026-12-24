/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package extauth

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// KeyDirectory is a directory that the workloads an API key works with may mount in a workspace, with
// everything below it.
type KeyDirectory struct {
	Workspace string `json:"workspace"`
	// Path is a clean absolute path other than "/", as spec.hostpath names it.
	Path string `json:"path"`
	// ReadOnly directories are mounted read-only.
	ReadOnly bool `json:"read_only"`
}

// Is reports whether hostpath names the directory. A path below it does not: a workload that writes the
// directory could make that path a symlink to another place. Neither does one with a ".." element.
func (d KeyDirectory) Is(workspace, hostpath string) bool {
	return d.Workspace == workspace && filepath.Clean(hostpath) == d.Path &&
		!slices.Contains(strings.Split(hostpath, "/"), "..")
}

// checkKeyDirectories returns an error for directories that cannot be enforced. One inside another is among
// them, also of another workspace, because workspaces can share a file system: a workload that writes the outer
// one could replace the inner one by a symlink.
func checkKeyDirectories(dirs []KeyDirectory) error {
	for i, d := range dirs {
		if d.Workspace == "" || !filepath.IsAbs(d.Path) || filepath.Clean(d.Path) != d.Path || d.Path == "/" {
			return fmt.Errorf("directory %q of workspace %q is not one an API key can be limited to", d.Path, d.Workspace)
		}
		for j, other := range dirs {
			if i == j || other.Path == d.Path && other.Workspace != d.Workspace {
				continue
			}
			if strings.HasPrefix(other.Path+"/", d.Path+"/") {
				return fmt.Errorf("directory %q of workspace %q is in the directory %q", other.Path, other.Workspace, d.Path)
			}
		}
	}
	return nil
}

type keyDirectoriesKey struct{}

// WithKeyDirectories returns a context that carries the directories of the API key a request was
// authenticated with. Without directories it returns ctx.
func WithKeyDirectories(ctx context.Context, dirs []KeyDirectory) context.Context {
	if len(dirs) == 0 {
		return ctx
	}
	return context.WithValue(ctx, keyDirectoriesKey{}, dirs)
}

// KeyDirectories returns the directories the API key of the request is limited to, nil when it is not.
func KeyDirectories(ctx context.Context) []KeyDirectory {
	dirs, _ := ctx.Value(keyDirectoriesKey{}).([]KeyDirectory)
	return dirs
}

// DirectoryKeyAllows reports whether an API key limited to directories may make the request, within its
// scopes: it reads, calls models, and uses the routes of workloads, whose handlers check what a workload
// mounts. Any other route could start a workload, or open a session in one, without that check. The path is
// taken as the router matches it, so one with dot segments is no route of workloads.
func DirectoryKeyAllows(r *http.Request) bool {
	root := "/" + strings.Trim(common.PrimusRouterCustomRootPath, "/") + "/workloads"
	isDot := func(segment string) bool { return segment == "." || segment == ".." }
	if rest, ok := strings.CutPrefix(r.URL.Path, root); ok && (rest == "" || rest[0] == '/') &&
		!slices.ContainsFunc(strings.Split(rest, "/"), isDot) {
		return true
	}
	return ReadOnly(r) || ModelCall(r)
}

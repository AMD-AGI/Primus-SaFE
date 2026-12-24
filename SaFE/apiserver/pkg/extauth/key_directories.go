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

// Contains reports whether the directory is hostpath or contains it. The check is lexical, and a path
// that is not absolute or has a ".." element is in no directory.
func (d KeyDirectory) Contains(workspace, hostpath string) bool {
	if d.Workspace != workspace || !filepath.IsAbs(hostpath) {
		return false
	}
	for _, elem := range strings.Split(hostpath, "/") {
		if elem == ".." {
			return false
		}
	}
	cleaned := filepath.Clean(hostpath)
	return cleaned == d.Path || strings.HasPrefix(cleaned, d.Path+"/")
}

// checkKeyDirectories returns an error for a directory that cannot be enforced.
func checkKeyDirectories(dirs []KeyDirectory) error {
	for _, d := range dirs {
		if d.Workspace == "" || !filepath.IsAbs(d.Path) || filepath.Clean(d.Path) != d.Path || d.Path == "/" {
			return fmt.Errorf("directory %q of workspace %q is not one an API key can be limited to", d.Path, d.Workspace)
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
// mounts. Any other route could start a workload, or open a session in one, without that check.
func DirectoryKeyAllows(r *http.Request) bool {
	segs := splitPath(r.URL.Path)
	prefix := strings.Split(strings.Trim(common.PrimusRouterCustomRootPath, "/"), "/")
	if len(segs) > len(prefix) && segs[len(prefix)] == "workloads" &&
		strings.Join(segs[:len(prefix)], "/") == strings.Join(prefix, "/") {
		return true
	}
	return ReadOnly(r) || ModelCall(r)
}

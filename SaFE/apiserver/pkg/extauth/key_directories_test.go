/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package extauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// The directories of an API key come with its answer. A key with directories is a scoped key whatever its scopes, and an
// answer whose directories cannot be enforced is an error, not a key without directories.
func TestIntrospectionKeyDirectories(t *testing.T) {
	dir := func(workspace, path string, readOnly bool) map[string]any {
		return map[string]any{"workspace": workspace, "path": path, "read_only": readOnly}
	}
	answer := func(scope string, dirs any) map[string]any {
		return map[string]any{"sub": "u1", "token_type": "api_key", "scope": scope, "directories": dirs}
	}
	f := newFakeIntrospector(t)
	f.accept("dirs", answer("safe.api", []any{dir("ws-a", "/shared/x", false), dir("ws-b", "/data", true)}))
	f.accept("no-scope", answer("", []any{dir("ws-a", "/shared/x", false)}))
	f.accept("none", answer("safe.api", []any{}))
	f.accept("side by side", answer("safe.api", []any{dir("ws-a", "/shared/x", false), dir("ws-a", "/shared/xy", false), dir("ws-b", "/shared/x", true)}))
	a := newIntrospection(t, f, newTestClock(), nil)

	id, err := introspect(a, "dirs", "")
	require.NoError(t, err)
	require.Equal(t, []KeyDirectory{{Workspace: "ws-a", Path: "/shared/x"}, {Workspace: "ws-b", Path: "/data", ReadOnly: true}}, id.Directories)
	require.True(t, id.ScopedKey)
	require.Equal(t, "true", f.lastCall().Form["key_directories"])

	id, err = introspect(a, "no-scope", "")
	require.NoError(t, err)
	require.True(t, id.ScopedKey)
	require.False(t, ScopeAllows(id.Scopes, httptest.NewRequest(http.MethodGet, "/api/v1/workloads", nil)))

	id, err = introspect(a, "side by side", "")
	require.NoError(t, err)
	require.Len(t, id.Directories, 3)

	id, err = introspect(a, "none", "")
	require.NoError(t, err)
	require.Empty(t, id.Directories)

	for name, dirs := range map[string]any{
		"relative":                            []any{dir("ws-a", "shared", false)},
		"not clean":                           []any{dir("ws-a", "/shared/../etc", false)},
		"root":                                []any{dir("ws-a", "/", false)},
		"no path":                             []any{dir("ws-a", "", false)},
		"no workspace":                        []any{dir("", "/shared", false)},
		"one in another":                      []any{dir("ws-a", "/shared/x/y", true), dir("ws-a", "/shared/x", false)},
		"one in another of another workspace": []any{dir("ws-a", "/shared/x", false), dir("ws-b", "/shared/x/y", false)},
		"twice":                               []any{dir("ws-a", "/shared/x", true), dir("ws-a", "/shared/x", false)},
		"not a list":                          "/shared",
		"not a session":                       nil,
	} {
		f.accept(name, answer("safe.api", dirs))
		if name == "not a session" {
			f.accept(name, map[string]any{"sub": "u1", "token_type": "session", "directories": []any{dir("ws-a", "/shared", false)}})
		}
		_, err = introspect(a, name, "")
		require.Error(t, err, name)
		require.NotErrorIs(t, err, ErrUnauthenticated, name)
	}
}

// Only the directory's own path in its own workspace names it. A path below it does not, because a workload that writes the
// directory can make that path a symlink.
func TestKeyDirectoryIs(t *testing.T) {
	d := KeyDirectory{Workspace: "ws-a", Path: "/shared/x"}
	for path, want := range map[string]bool{
		"/shared/x": true, "/shared/x/": true, "/shared//x": true, "/shared/x/y": false, "/shared/xy": false, "/shared": false,
		"/shared/x/../z": false, "/shared/x/l/..": false, "/shared/y/../x": false, "shared/x": false, "": false,
	} {
		require.Equal(t, want, d.Is("ws-a", path), path)
		require.False(t, d.Is("ws-b", path), path)
	}
	require.Nil(t, KeyDirectories(WithKeyDirectories(t.Context(), nil)))
	require.Equal(t, []KeyDirectory{d}, KeyDirectories(WithKeyDirectories(t.Context(), []KeyDirectory{d})))
}

// A key with directories reads, calls models and works with workloads; everything else that changes something, or opens a
// session elsewhere, could start or reach a workload whose mounts nobody checks.
func TestDirectoryKeyAllows(t *testing.T) {
	for _, tt := range []struct {
		method, path string
		upgrade      bool
		want         bool
	}{
		{http.MethodPost, "/api/v1/workloads", false, true},
		{http.MethodPatch, "/api/v1/workloads/w1", false, true},
		{http.MethodDelete, "/api/v1/workloads/w1", false, true},
		{http.MethodPost, "/api/v1/workloads/w1/resume", false, true},
		{http.MethodPost, "/api/v1/workloads/w1/logs", false, true},
		{http.MethodGet, "/api/v1/workloads/w1/pods/p1/webshell", true, true},
		{http.MethodGet, "/api/v1/workspaces/ws-a", false, true},
		{http.MethodPost, "/api/v1/llm-proxy/v1/messages", false, true},
		{http.MethodPost, "/api/v1/opsjobs", false, false},
		{http.MethodPost, "/api/v1/playground/models/m1/deploy", false, false},
		{http.MethodPost, "/api/v1/optimization/tasks", false, false},
		{http.MethodPost, "/api/v1/workloads/../opsjobs", false, false},
		{http.MethodPost, "/api/v1/workloads/./w1", false, false},
		{http.MethodPost, "/api/v1/opsjobs/../workloads", false, false},
		{http.MethodPost, "/api/v1/workloadsx", false, false},
		{http.MethodPatch, "/api/v1/workspaces/ws-a", false, false},
		{http.MethodPost, "/other/workloads", false, false},
		{http.MethodGet, "/api/v1/nodes/n1", true, false},
	} {
		r := httptest.NewRequest(tt.method, tt.path, nil)
		if tt.upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		require.Equal(t, tt.want, DirectoryKeyAllows(r), "%s %s", tt.method, tt.path)
	}
}

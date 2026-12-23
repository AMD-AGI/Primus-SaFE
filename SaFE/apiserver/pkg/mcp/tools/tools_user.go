// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

const (
	// maxUserLimit caps how many users one user_list call returns; defaultUserLimit applies when
	// the caller gives no limit.
	maxUserLimit     = 500
	defaultUserLimit = 50
)

func userTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		userSelf(),
		userList(),
		userGet(),
		userWorkspaces(),
		userSettingsGet(),
		userUpdate(),
		userSettingsUpdate(),
	}
}

func userSelf() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "user_self",
		Description: "Get the record of the user making the call: name, email, roles, the workspaces the user can use and the ones the user manages. " +
			"Use it to answer who the caller is and what the caller may do. apikey_current describes the API key, not the user.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			if _, err := parseParams(raw); err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodGet, "/users/self", nil)
		},
	}
}

func userList() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "user_list",
		Description: "List the users the caller may see: id, name, email, roles, workspaces and restriction. Use it to find the ID of a user by name or email. " +
			"Returns at most limit users, bounded in size; `truncated` is true when users were left out: narrow with a filter.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":         prop("string", "Exact user name"),
				"email":        prop("string", "Exact email address"),
				"workspace_id": prop("string", "Only users with access to this workspace; each then has `sources`, how the user reaches it"),
				"limit":        prop("integer", "Maximum number of users, default 50, at most 500"),
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			q := url.Values{}
			// The API unescapes the name and the email once more than the query string.
			for _, k := range []string{"name", "email"} {
				if v := getStr(p, k); v != "" {
					q.Set(k, url.QueryEscape(v))
				}
			}
			setQuery(q, p, "workspace_id", "workspaceId")
			path := "/users"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			out, err := APICall(ctx, http.MethodGet, path, nil)
			if err != nil {
				return nil, err
			}
			return boundItems(out, clampedInt(p, "limit", defaultUserLimit, maxUserLimit)), nil
		},
	}
}

func userGet() *mcpserver.MCPTool {
	return restTool("user_get",
		"Get the record of a user: name, email, roles, workspaces, managed workspaces and restriction. user_self returns the caller's own.",
		map[string]any{"user_id": prop("string", "User ID")},
		restCall{method: http.MethodGet, path: "/users/%s", pathArgs: []string{"user_id"}})
}

// userOrSelf returns the user argument of a call, escaped for the path, and the caller when it is
// absent. An argument that is given but empty is an error, not the caller.
func userOrSelf(p map[string]any) (string, error) {
	if p["user_id"] == nil {
		return "self", nil
	}
	v, err := requiredStr(p, "user_id")
	return url.PathEscape(v), err
}

func userWorkspaces() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "user_workspaces",
		Description: "List the workspaces a user can use, the ones the user manages and the ones where the user is an important user. " +
			"The lists are empty for a system administrator, who reaches every workspace. " +
			"For another user only the workspaces whose access the caller may change are listed.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": prop("string", "ID of another user, for callers who may manage users. Leave it out for the caller"),
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			user, err := userOrSelf(p)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodGet, "/users/"+user+"/workspaces", nil)
		},
	}
}

func userSettingsGet() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "user_settings_get",
		Description: "Get the settings of a user: whether email notification of workload status changes is enabled",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"user_id": prop("string", "ID of another user, for callers who may manage users. Leave it out for the caller"),
			},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			user, err := userOrSelf(p)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodGet, "/users/"+user+"/settings", nil)
		},
	}
}

func userUpdate() *mcpserver.MCPTool {
	return restTool("user_update",
		"Change a user: roles, workspaces, restriction, email or avatar. An argument left out is not changed. "+
			"A workspace that does not exist and a role that cannot be assigned, such as workspace-admin, are dropped without an error: check with user_get. "+
			"With external authentication, granting a platform role and changing the restriction are refused. This tool does not set a password.",
		map[string]any{
			"user_id":           prop("string", "User ID"),
			"add_workspaces":    propArray(prop("string", ""), "Workspaces to give the user access to; not together with workspaces"),
			"remove_workspaces": propArray(prop("string", ""), "Workspaces to take from the user; not together with workspaces"),
			"workspaces":        propArray(prop("string", ""), "Workspaces the user can access; replaces the whole list. Prefer add_workspaces and remove_workspaces"),
			"roles":             propArray(prop("string", ""), "Roles, e.g. system-admin, system-admin-readonly, default; replaces the whole list"),
			"restricted_type":   prop("integer", "0 normal, 1 frozen"),
			"email":             prop("string", "New email address"),
			"avatar_url":        prop("string", "New avatar URL"),
		},
		restCall{method: http.MethodPatch, path: "/users/%s", pathArgs: []string{"user_id"},
			body: []bodyField{{"add_workspaces", "addWorkspaces"}, {"remove_workspaces", "removeWorkspaces"}, {"workspaces", "workspaces"},
				{"roles", "roles"}, {"restricted_type", "restrictedType"}, {"email", "email"}, {"avatar_url", "avatarUrl"}}})
}

func userSettingsUpdate() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "user_settings_update",
		Description: "Turn email notification of workload status changes on or off for a user",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"enable_notification": prop("boolean", "Whether email notification is enabled"),
				"user_id":             prop("string", "ID of another user, for callers who may manage users. Leave it out for the caller"),
			},
			"required": []string{"enable_notification"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			enable, ok := getBool(p, "enable_notification")
			if !ok {
				return nil, fmt.Errorf("enable_notification is required")
			}
			user, err := userOrSelf(p)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodPut, "/users/"+user+"/settings", map[string]any{"enableNotification": enable})
		},
	}
}

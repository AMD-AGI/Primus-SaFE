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

// workspaceMemberTools are the tools for who may use a workspace and how much each may use.
func workspaceMemberTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		workspaceMembers(),
		workspaceMemberPolicies(),
		workspaceEffectivePolicy(),
		workspaceCatalog(),
		workspaceUpdateTeams(),
		workspaceSetTiers(),
		workspaceSetMemberPolicy(),
		workspaceBatchMemberPolicies(),
		workspaceSetImportantUser(),
	}
}

// workspaceIDProp describes the workspace argument of the member tools.
func workspaceIDProp() map[string]any {
	return prop("string", "Workspace ID (format: clusterId-workspaceName)")
}

// workspaceTeamSchema describes the binding of a team to a workspace.
func workspaceTeamSchema() map[string]any {
	return propObject(map[string]any{
		"name": prop("string", "Team ID"),
		"role": propEnum("string", "Role of the team's members in the workspace, default member",
			[]string{"member", "manager"}),
	}, "")
}

// configVersionProp describes the optimistic lock of the policy tools.
func configVersionProp() map[string]any {
	return prop("string", "resourceVersion returned by workspace_member_policies: the change is refused with a conflict when the policies changed since")
}

func workspaceMembers() *mcpserver.MCPTool {
	return restTool("workspace_members",
		"List who can use a workspace: direct users (role, important user mark), bound teams and platform groups, each with the source of the access. "+
			"Needs the right to read the workspace.",
		map[string]any{"workspace_id": workspaceIDProp()},
		restCall{method: http.MethodGet, path: "/workspaces/%s/members", pathArgs: []string{"workspace_id"}})
}

func workspaceMemberPolicies() *mcpserver.MCPTool {
	return restTool("workspace_member_policies",
		"List the quota tiers and personal limits of a workspace: the default tier, the tier of each team, and for each member that has one bound the tier, "+
			"the personal limits and the resource ceiling that results. For system administrators and managers of the workspace.",
		map[string]any{
			"workspace_id": workspaceIDProp(),
			"users":        prop("string", "User IDs to include even when nothing is bound for them, comma separated"),
		},
		restCall{method: http.MethodGet, path: "/workspaces/%s/member-policies", pathArgs: []string{"workspace_id"},
			query: []bodyField{{"users", "users"}}})
}

func workspaceEffectivePolicy() *mcpserver.MCPTool {
	return restTool("workspace_effective_policy",
		"Get the policy that applies to one user's workloads of one kind in a workspace: resource ceilings, maximum runtime, low utilization reclaim and idle time, "+
			"each with the policy it comes from. A user may ask for themselves, a workspace manager for any member.",
		map[string]any{
			"workspace_id":  workspaceIDProp(),
			"workload_kind": prop("string", "Workload kind, e.g. PyTorchJob, Authoring, Deployment, Sandbox"),
			"user_id":       prop("string", "User ID, default the caller"),
		},
		restCall{method: http.MethodGet, path: "/workspaces/%s/effective-policy", pathArgs: []string{"workspace_id"},
			required: []string{"workload_kind"},
			query:    []bodyField{{"workload_kind", "workloadKind"}, {"user_id", "user"}}})
}

func workspaceCatalog() *mcpserver.MCPTool {
	return restTool("workspace_catalog",
		"List the workspaces that accept access requests, with their managers and teams and the caller's status in each (member, pending or none).",
		map[string]any{},
		restCall{method: http.MethodGet, path: "/workspaces/catalog"})
}

func workspaceUpdateTeams() *mcpserver.MCPTool {
	return restTool("workspace_update_teams",
		"Bind teams to a workspace or unbind them; the other bindings are kept. "+
			"Any change to the bindings needs a system administrator.",
		map[string]any{
			"workspace_id": workspaceIDProp(),
			"add":          propArray(workspaceTeamSchema(), "Teams to bind; a team that is already bound gets the given role"),
			"remove":       propArray(prop("string", ""), "IDs of the teams to unbind"),
		},
		restCall{method: http.MethodPut, path: "/workspaces/%s/teams", pathArgs: []string{"workspace_id"},
			body: []bodyField{{"add", "add"}, {"remove", "remove"}}})
}

func workspaceSetTiers() *mcpserver.MCPTool {
	return restTool("workspace_set_tiers",
		"Set the quota tier of a workspace's members by default and by team. An argument left out is not changed. System administrators only.",
		map[string]any{
			"workspace_id":     workspaceIDProp(),
			"default":          prop("string", "Tier of the members no team or personal tier applies to; an empty string removes it"),
			"teams":            propObject(map[string]any{}, "Tier of each named team, as {team ID: tier}; an empty tier removes the team's"),
			"resource_version": configVersionProp(),
		},
		restCall{method: http.MethodPut, path: "/workspaces/%s/tiers", pathArgs: []string{"workspace_id"},
			body: []bodyField{{"default", "default"}, {"teams", "teams"}, {"resource_version", "resourceVersion"}}})
}

func workspaceSetMemberPolicy() *mcpserver.MCPTool {
	resourceCap := propObject(map[string]any{
		"cpu":    prop("string", "CPU cores, e.g. '64'"),
		"memory": prop("string", "Memory, e.g. '512Gi'"),
		"gpu":    prop("string", "Number of GPUs, e.g. '8'"),
	}, "Ceiling of the member's concurrent workloads, above the one of the tier; '-1' lifts a dimension")
	personal := map[string]any{
		"maxResources":         resourceCap,
		"maxRuntime":           propObject(map[string]any{}, "Longest timeout in seconds by workspace scope, e.g. {\"Train\": 86400}, above the one of the tier; -1 lifts it"),
		"idleTime":             prop("string", "Sandbox idle time, e.g. '4h', above the one of the tier; '-1' lifts it"),
		"lowUtilizationExempt": prop("boolean", "Exempt the member's workloads from low utilization reclaim"),
	}
	return restTool("workspace_set_member_policy",
		"Set the quota tier or the personal limits of one member of a workspace. An argument left out is not changed. "+
			"For system administrators and managers of the workspace; the tier needs a system administrator.",
		map[string]any{
			"workspace_id": workspaceIDProp(),
			"user_id":      prop("string", "User ID of the member"),
			"tier":         prop("string", "Tier to bind; an empty string gives back the tier of the member's team or the default"),
			"personal": propObject(personal, "Personal limits, which only relax what the tier allows: to limit a member further, bind a lower tier. "+
				"Replaces all of the member's personal limits; an empty object removes them"),
			"resource_version": configVersionProp(),
		},
		restCall{method: http.MethodPut, path: "/workspaces/%s/members/%s/policy", pathArgs: []string{"workspace_id", "user_id"},
			check: func(p map[string]any) error { return checkKnownNames("personal", p["personal"], personal) },
			body:  []bodyField{{"tier", "tier"}, {"personal", "personal"}, {"resource_version", "resourceVersion"}}})
}

// checkKnownNames returns an error for a name in an object, or in an object in it, that its schema
// does not declare. A schema without declared names takes any.
func checkKnownNames(path string, value any, props map[string]any) error {
	object, _ := value.(map[string]any)
	for name, v := range object {
		schema, ok := props[name].(map[string]any)
		if !ok {
			return fmt.Errorf("%s.%s is not known", path, name)
		}
		if nested, _ := schema["properties"].(map[string]any); len(nested) > 0 {
			if err := checkKnownNames(path+"."+name, v, nested); err != nil {
				return err
			}
		}
	}
	return nil
}

func workspaceBatchMemberPolicies() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workspace_batch_member_policies",
		Description: "Set one quota tier for many members of a workspace. Each member is written on its own: the reply lists an error for each one that failed. " +
			"System administrators only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace_id": workspaceIDProp(),
				"user_ids":     propNonEmptyArray(prop("string", ""), "User IDs of the members, at most 200"),
				"tier":         prop("string", "Tier to bind; an empty string gives back the tier of the member's team or the default"),
			},
			"required": []string{"workspace_id", "user_ids", "tier"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id, err := requiredStr(p, "workspace_id")
			if err != nil {
				return nil, err
			}
			for _, arg := range []string{"user_ids", "tier"} {
				if !given(p, arg) {
					return nil, fmt.Errorf("%s is required", arg)
				}
			}
			body := map[string]any{"users": p["user_ids"], "change": map[string]any{"tier": p["tier"]}}
			return APICall(ctx, http.MethodPost, "/workspaces/"+url.PathEscape(id)+"/member-policies/batch", body)
		},
	}
}

func workspaceSetImportantUser() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "workspace_set_important_user",
		Description: "Mark a member of a workspace as an important user of it, which allows high priority there, or clear the mark. " +
			"For system administrators and managers of the workspace.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"workspace_id": workspaceIDProp(),
				"user_id":      prop("string", "User ID of the member"),
				"important":    prop("boolean", "true marks the user, false clears the mark"),
			},
			"required": []string{"workspace_id", "user_id", "important"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id, err := requiredStr(p, "workspace_id")
			if err != nil {
				return nil, err
			}
			user, err := requiredStr(p, "user_id")
			if err != nil {
				return nil, err
			}
			important, ok := getBool(p, "important")
			if !ok {
				return nil, fmt.Errorf("important is required")
			}
			method := http.MethodDelete
			if important {
				method = http.MethodPut
			}
			return APICall(ctx, method, "/workspaces/"+url.PathEscape(id)+"/members/"+url.PathEscape(user)+"/important", nil)
		},
	}
}

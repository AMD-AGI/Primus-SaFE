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

func flavorTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		flavorList(),
		flavorGet(),
		flavorAvail(),
	}
}

func flavorList() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "flavor_list",
		Description: "List all available node flavors. Must call this tool to get flavor_id before creating a workspace.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			return APICall(ctx, http.MethodGet, "/nodeflavors", nil)
		},
	}
}

func flavorGet() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name:        "flavor_get",
		Description: "Get detailed information of a specific node flavor",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"flavor_id": prop("string", "Node flavor ID"),
			},
			"required": []string{"flavor_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			return APICall(ctx, http.MethodGet, fmt.Sprintf("/nodeflavors/%s", url.PathEscape(getStr(p, "flavor_id"))), nil)
		},
	}
}

func flavorAvail() *mcpserver.MCPTool {
	return &mcpserver.MCPTool{
		Name: "flavor_avail",
		Description: "Get what one node of a flavor offers to workloads: the flavor's capacity per node minus the configured reserves " +
			"(ephemeral storage is also capped at the configured maximum share of the disk). It is a per-node figure, not the free " +
			"resources of a workspace or a cluster, and it does not change with what is running. " +
			"The workspace's remaining quota is the availQuota of workspace_get.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"flavor_id": prop("string", "Node flavor ID"),
			},
			"required": []string{"flavor_id"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			id := getStr(p, "flavor_id")
			if id == "" {
				return nil, fmt.Errorf("flavor_id is required")
			}
			return APICall(ctx, http.MethodGet, "/nodeflavors/"+url.PathEscape(id)+"/avail", nil)
		},
	}
}

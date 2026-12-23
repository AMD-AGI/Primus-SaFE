// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

// serviceTools are the tools for the services of the platform itself.
func serviceTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		serviceLogs(),
	}
}

func serviceLogs() *mcpserver.MCPTool {
	props := searchWindowSchema(map[string]any{
		"service_name": prop("string", "Service name: primus-safe-apiserver, primus-safe-resource-manager, primus-safe-job-manager or primus-safe-webhooks"),
		"keywords":     propArray(prop("string", ""), "Only lines containing all of these words"),
	})
	props["since"] = prop("string", "Start of the time range, UTC RFC 3339, e.g. 2026-11-03T08:00:00.000Z. Default: 7 days before the end")
	props["until"] = prop("string", "End of the time range, same format. Default: now")
	return &mcpserver.MCPTool{
		Name: "service_logs",
		Description: "Search the stored logs of a service of the SaFE platform itself, not of a workload (workload_logs reads those). System administrators only; " +
			"it fails with a server error where the control plane has no log store. " +
			"Returns {total, returned, truncated, lines:[{time, message, pod, node, stream}]}, newest first unless order is asc, bounded in count and size. " +
			"`truncated` is true when lines were left out, a message was cut, or more lines matched than returned: narrow with keywords or a time range, " +
			"or page with `offset`.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []string{"service_name"},
		},
		Handler: func(ctx context.Context, raw json.RawMessage) (any, error) {
			p, err := parseParams(raw)
			if err != nil {
				return nil, err
			}
			name, err := requiredStr(p, "service_name")
			if err != nil {
				return nil, err
			}
			body, err := searchWindow(p, defaultLogLimit)
			if err != nil {
				return nil, err
			}
			if kw, ok := p["keywords"].([]any); ok && len(kw) > 0 {
				body["keywords"] = kw
			}
			out, err := APICall(ctx, http.MethodPost, "/service/"+url.PathEscape(name)+"/logs", body)
			if err != nil {
				return nil, err
			}
			offset, _ := body["offset"].(int)
			return compactLogReply(out, offset, false), nil
		},
	}
}

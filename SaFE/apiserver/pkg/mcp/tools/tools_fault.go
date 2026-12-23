// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"fmt"
	"net/http"

	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

// maxFaultLimit caps how many faults one fault_list call returns.
const maxFaultLimit = 500

// faultTools are the tools for the faults the node agents report.
func faultTools() []*mcpserver.MCPTool {
	return []*mcpserver.MCPTool{
		faultList(),
		faultStop(),
		faultDelete(),
	}
}

func faultList() *mcpserver.MCPTool {
	return restTool("fault_list",
		"List the faults recorded for nodes: monitor, message, action (e.g. a taint) and times, newest first. A fault is open while its deletionTime is empty, "+
			"whatever its phase. A taint that was set on a node by hand has no fault: node_get lists the taints. "+
			"Records of the platform's own tasks, whose monitor ID starts with 5, are listed only when monitor_id names them. "+
			"The reply is bounded in size: `truncated` is true when it left out faults of the page, continue with offset. System administrators only by default.",
		map[string]any{
			"node_id":    prop("string", "Filter by node ID (fuzzy match)"),
			"cluster_id": prop("string", "Filter by cluster ID"),
			"monitor_id": prop("string", "Filter by the ID of the node agent monitor, comma separated for several"),
			"only_open":  prop("boolean", "Only the faults that are open now"),
			"limit":      prop("integer", "Items per page, default 100, at most 500"),
			"offset":     prop("integer", "Items to skip, for paging, default 0"),
			"sort_by":    prop("string", "Sort field: creationTime (default), updateTime, deletionTime, node, cluster, monitorId or phase"),
			"order":      propEnum("string", "Sort order, default desc", []string{"desc", "asc"}),
		},
		restCall{method: http.MethodGet, path: "/faults",
			query: []bodyField{{"node_id", "nodeId"}, {"cluster_id", "clusterId"}, {"monitor_id", "monitorId"}, {"only_open", "onlyOpen"},
				{"limit", "limit"}, {"offset", "offset"}, {"sort_by", "sortBy"}, {"order", "order"}},
			check: func(p map[string]any) error {
				if !given(p, "limit") {
					return nil
				}
				n, ok := getInt(p, "limit")
				if !ok {
					return fmt.Errorf("limit must be an integer at most %d", maxFaultLimit)
				}
				if n > maxFaultLimit {
					n = maxFaultLimit
				}
				p["limit"] = n
				return nil
			},
			reply: func(_ map[string]any, out any) any { return boundItems(out, maxFaultLimit) }})
}

func faultStop() *mcpserver.MCPTool {
	return restTool("fault_stop",
		"Close an open fault, which removes the taint it put on the node, and keep its record. It does not repair the node. "+
			"An ID that names no open fault changes nothing and is no error.",
		map[string]any{"fault_id": prop("string", "Fault ID, the `id` returned by fault_list")},
		restCall{method: http.MethodPost, path: "/faults/%s/stop", pathArgs: []string{"fault_id"}})
}

func faultDelete() *mcpserver.MCPTool {
	return restTool("fault_delete", "Close a fault as fault_stop does and delete its record. An ID that names no fault is no error",
		map[string]any{"fault_id": prop("string", "Fault ID, the `id` returned by fault_list")},
		restCall{method: http.MethodDelete, path: "/faults/%s", pathArgs: []string{"fault_id"}})
}

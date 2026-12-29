/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

// OpsExecRequest is a read-only command the operations agent asks SaFE to run.
// SaFE filters against the server allowlist and executes; the agent chooses among allowed commands.
type OpsExecRequest struct {
	// Command must pass the server allowlist for the target (cluster master or node).
	Command string `json:"command" binding:"required"`
	// TimeoutSeconds caps how long the command may run; 1–60, default 30.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// OpsExecResponse is the outcome of that command. Credentials never appear here.
type OpsExecResponse struct {
	ExitCode  int    `json:"exitCode"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	// Target describes where the command ran (master node id, or node id via jump).
	Target string `json:"target,omitempty"`
}

// NodeOpsExecRequest is kept as an alias for older callers and MCP body mapping.
type NodeOpsExecRequest = OpsExecRequest

// NodeOpsExecResponse is kept as an alias for older callers and MCP body mapping.
type NodeOpsExecResponse = OpsExecResponse

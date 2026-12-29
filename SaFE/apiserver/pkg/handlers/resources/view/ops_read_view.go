/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

// OpsReadRequest is a read-only command the operations agent asks SaFE to run.
// SaFE filters against the server allowlist and executes; the agent chooses among allowed commands.
type OpsReadRequest struct {
	// Command must pass the server allowlist for the target (cluster master or node).
	Command string `json:"command" binding:"required"`
	// TimeoutSeconds caps how long the command may run; 1–60, default 30.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// OpsReadResponse is the outcome of that command. Credentials never appear here.
type OpsReadResponse struct {
	ExitCode  int    `json:"exitCode"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	// Target describes where the command ran (master node id, or node id via jump).
	Target string `json:"target,omitempty"`
}

// NodeOpsReadRequest is kept as an alias for older callers and MCP body mapping.
type NodeOpsReadRequest = OpsReadRequest

// NodeOpsReadResponse is kept as an alias for older callers and MCP body mapping.
type NodeOpsReadResponse = OpsReadResponse

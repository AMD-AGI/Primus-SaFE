/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"regexp"
	"strings"
)

// routerPattern recognises the request-routing tier of a serving deployment.
var routerPattern = regexp.MustCompile(`(?i)infera\.server|--router-backend|--router-policy`)

// servingRole derives an instance's role within a serving deployment.
//
// In a disaggregated deployment every instance runs the same image and the
// same module, differing only in flags: one holds the prefill stage, another
// the decode stage. Their queue depth and batch size measure different things
// and reading them as one number hides which stage is saturated. The
// workload's intent cannot answer this, because one intent is shared by every
// instance beneath it, so the role comes from the instance's own command.
//
// An empty result means the deployment is not disaggregated, or the command
// was never recorded; callers label the instance by name alone in that case.
func servingRole(command string) string {
	if command == "" {
		return ""
	}
	// Commands are stored as the launcher records them, which for these
	// workloads puts the real arguments inside a base64 payload.
	decoded := decodeWrappedArgs(command)

	if mode := flagValue(decoded, "--disaggregation-mode"); mode != "" {
		return mode
	}
	// A router terminates client requests and forwards them without holding a
	// KV cache, so its load numbers are not comparable to a worker's.
	if routerPattern.MatchString(decoded) {
		return "router"
	}
	return ""
}

// flagValue returns the value of flag, accepting both "--flag value" and
// "--flag=value".
func flagValue(command, flag string) string {
	fields := strings.Fields(command)
	for i, field := range fields {
		if field == flag && i+1 < len(fields) {
			return strings.Trim(fields[i+1], `"'`)
		}
		if value, found := strings.CutPrefix(field, flag+"="); found {
			return strings.Trim(value, `"'`)
		}
	}
	return ""
}

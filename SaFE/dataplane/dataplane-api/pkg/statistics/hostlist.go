/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"fmt"
	"strconv"
	"strings"
)

// splitNodes expands a Slurm node list such as "gpu-[01-03,07],login1" into node names. It must
// expand as telemetry-gateway's workload cache does, which attributes a Slurm job's telemetry to
// the same nodes.
func splitNodes(nodes string) []string {
	var out []string
	for _, item := range splitTopLevel(nodes) {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, expandHostlist(item)...)
		}
	}
	return out
}

// splitTopLevel splits a node list at the commas outside brackets.
func splitTopLevel(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// maxHostlistNodes bounds what one item expands to, so a malformed list such as n[0-99999999]
// cannot allocate without bound.
const maxHostlistNodes = 4096

// expandHostlist expands the bracketed ranges of one item; an item it cannot read, or that would
// expand to more than maxHostlistNodes names, is kept as is.
func expandHostlist(item string) []string {
	if out, ok := expandBounded(item); ok {
		return out
	}
	return []string{item}
}

// expandBounded expands item; false when any part of it expands to more than maxHostlistNodes
// names. A group it cannot read is kept as is.
func expandBounded(item string) ([]string, bool) {
	open := strings.Index(item, "[")
	if open < 0 {
		return []string{item}, true
	}
	end := strings.Index(item[open:], "]")
	if end < 0 {
		return []string{item}, true
	}
	end += open
	prefix, spec, rest := item[:open], item[open+1:end], item[end+1:]
	var heads []string
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		lo, hi, ok := strings.Cut(part, "-")
		if !ok {
			heads = append(heads, prefix+part)
			continue
		}
		from, err1 := strconv.Atoi(lo)
		to, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || to < from {
			return []string{item}, true
		}
		if to-from >= maxHostlistNodes-len(heads) {
			return nil, false
		}
		width := 0
		if len(lo) > 1 && lo[0] == '0' {
			width = len(lo)
		}
		for i := from; i <= to; i++ {
			heads = append(heads, fmt.Sprintf("%s%0*d", prefix, width, i))
		}
	}
	tails, ok := expandBounded(rest)
	if !ok || len(heads)*len(tails) > maxHostlistNodes {
		return nil, false
	}
	out := make([]string, 0, len(heads)*len(tails))
	for _, head := range heads {
		for _, tail := range tails {
			out = append(out, head+tail)
		}
	}
	return out, true
}

// spreadGPUs adds a job's GPUs to its nodes, split evenly, the remainder to the first nodes.
func spreadGPUs(into map[string]int, nodes []string, gpus int) {
	if len(nodes) == 0 || gpus <= 0 {
		return
	}
	each, extra := gpus/len(nodes), gpus%len(nodes)
	for i, node := range nodes {
		n := each
		if i < extra {
			n++
		}
		into[node] += n
	}
}

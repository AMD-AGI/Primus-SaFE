/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"encoding/json"
	"fmt"
	"strings"
)

// parsePDWorkers counts prefill and decode pools from a router worker listing.
// The listing is a serving-profile concern (Infera PD, or any other stack that
// publishes the same JSON); missing pools are only meaningful when this parse
// ran because Collection.Discovery asked for it.
func parsePDWorkers(body []byte) (prefill, decode int, err error) {
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, 0, fmt.Errorf("pd workers json: %w", err)
	}
	prefill, decode = countPDPools(payload)
	return prefill, decode, nil
}

func countPDPools(node any) (prefill, decode int) {
	switch typed := node.(type) {
	case map[string]any:
		if mode := workerMode(typed); mode != "" {
			if !workerPresent(typed) {
				return 0, 0
			}
			switch mode {
			case "prefill":
				return 1, 0
			case "decode":
				return 0, 1
			}
			return 0, 0
		}
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "prefill", "prefill_workers", "prefill_urls":
				prefill += countEntries(child)
			case "decode", "decode_workers", "decode_urls":
				decode += countEntries(child)
			default:
				p, d := countPDPools(child)
				prefill += p
				decode += d
			}
		}
	case []any:
		for _, child := range typed {
			if mode := workerMode(child); mode != "" {
				if !workerPresent(child) {
					continue
				}
				switch mode {
				case "prefill":
					prefill++
				case "decode":
					decode++
				}
				continue
			}
			p, d := countPDPools(child)
			prefill += p
			decode += d
		}
	}
	return prefill, decode
}

func countEntries(node any) int {
	switch typed := node.(type) {
	case []any:
		n := 0
		for _, item := range typed {
			if workerPresent(item) {
				n++
			}
		}
		return n
	case map[string]any:
		return len(typed)
	case string:
		if typed != "" {
			return 1
		}
	}
	return 0
}

func workerMode(node any) string {
	m, ok := node.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"disagg_mode", "disaggregation_mode", "mode"} {
		if value, ok := m[key].(string); ok {
			return strings.ToLower(value)
		}
	}
	return ""
}

func workerPresent(node any) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return true
	}
	if raw, ok := m["status"].(string); ok {
		status := strings.ToLower(raw)
		return status == "" || status == "active" || status == "ready" || status == "healthy"
	}
	if raw, ok := m["is_healthy"].(bool); ok {
		return raw
	}
	return true
}

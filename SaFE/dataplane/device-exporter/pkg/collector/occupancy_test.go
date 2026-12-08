/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"encoding/json"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// TestPidFromProcessInfo covers the polymorphic process_info field: an object
// carries a pid, while the idle string form ("No running processes detected")
// must resolve to 0 instead of breaking parsing.
func TestPidFromProcessInfo(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int64
	}{
		{"object with pid", `{"pid": 12345, "name": "python"}`, 12345},
		{"idle string", `"No running processes detected"`, 0},
		{"empty", ``, 0},
		{"null", `null`, 0},
		{"object without pid", `{"name": "python"}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pidFromProcessInfo(json.RawMessage(c.raw)); got != c.want {
				t.Errorf("pidFromProcessInfo(%s) = %d, want %d", c.raw, got, c.want)
			}
		})
	}
}

// TestAmdSmiProcessMixedOccupancy verifies that a node with some GPUs busy
// (object process_info) and some idle (string process_info) parses cleanly and
// yields the busy pids, instead of the whole array failing to unmarshal.
func TestAmdSmiProcessMixedOccupancy(t *testing.T) {
	raw := `WARNING: something noisy
[
  {"gpu": 0, "process_list": [{"process_info": {"pid": 1001}}]},
  {"gpu": 1, "process_list": [{"process_info": {"pid": 1002}}]},
  {"gpu": 2, "process_list": [{"process_info": "No running processes detected"}]},
  {"gpu": 3, "process_list": [{"process_info": "No running processes detected"}]}
]`

	jsonStr := model.ExtractJSON(raw)
	if jsonStr == "" {
		t.Fatalf("ExtractJSON returned empty for mixed output")
	}

	var entries []amdSmiProcEntry
	if err := json.Unmarshal([]byte(jsonStr), &entries); err != nil {
		t.Fatalf("unmarshal mixed amd-smi output: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 gpu entries, got %d", len(entries))
	}

	gotPIDs := map[int]int64{}
	for _, e := range entries {
		for _, p := range e.ProcessList {
			if pid := pidFromProcessInfo(p.ProcessInfo); pid > 0 {
				gotPIDs[e.GPU] = pid
			}
		}
	}

	if gotPIDs[0] != 1001 || gotPIDs[1] != 1002 {
		t.Errorf("busy GPU pids = %v, want gpu0=1001 gpu1=1002", gotPIDs)
	}
	if _, ok := gotPIDs[2]; ok {
		t.Errorf("idle gpu2 should have no pid, got %d", gotPIDs[2])
	}
	if _, ok := gotPIDs[3]; ok {
		t.Errorf("idle gpu3 should have no pid, got %d", gotPIDs[3])
	}
}

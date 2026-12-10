/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"encoding/json"
	"testing"
)

func TestExternalStageRank(t *testing.T) {
	stages := []string{
		ExternalStageQueued, ExternalStageProvisioning, ExternalStageWaitingNode,
		ExternalStageStarting, ExternalStageRunning, ExternalStageReleasing,
	}
	for i, s := range stages {
		if got := ExternalStageRank(s); got != i+1 {
			t.Errorf("ExternalStageRank(%q) = %d, want %d", s, got, i+1)
		}
	}
	// A node coming up is a reason of waiting_node, not a stage of its own.
	for _, s := range []string{"", "unknown", "Running", "node_bootstrapping"} {
		if got := ExternalStageRank(s); got != 0 {
			t.Errorf("ExternalStageRank(%q) = %d, want 0", s, got)
		}
	}
}

// An object written before the stage fields existed reads with an empty stage, and a
// client built before them reads an object that carries them.
func TestWorkloadExternalExecutionStageCompatibility(t *testing.T) {
	var state WorkloadExternalExecution
	if err := json.Unmarshal([]byte(`{"placementMode":"kube-scheduler","dispatchGeneration":2}`), &state); err != nil {
		t.Fatal(err)
	}
	if state.Stage != "" || state.StageSince != nil || state.StageReason != "" {
		t.Fatalf("stage of an older object = %+v", state)
	}

	raw := []byte(`{"placementMode":"kube-scheduler","stage":"waiting_node",` +
		`"stageSince":"2026-01-01T00:00:00Z","stageReason":"QueuedAtSite"}`)
	var older struct {
		PlacementMode string `json:"placementMode,omitempty"`
	}
	if err := json.Unmarshal(raw, &older); err != nil || older.PlacementMode != ExternalPlacementKubeScheduler {
		t.Fatalf("an older client could not read the object: %v %+v", err, older)
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.Stage != ExternalStageWaitingNode || state.StageReason != "QueuedAtSite" || state.StageSince == nil {
		t.Fatalf("stage fields = %+v", state)
	}
	out, err := json.Marshal(WorkloadExternalExecution{PlacementMode: ExternalPlacementKubeScheduler})
	if err != nil || string(out) != `{"placementMode":"kube-scheduler"}` {
		t.Fatalf("empty stage fields are written: %s %v", out, err)
	}
}

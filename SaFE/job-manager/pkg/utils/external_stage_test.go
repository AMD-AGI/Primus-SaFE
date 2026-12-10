/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package utils

import (
	"testing"
	"time"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

var stageT0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestAdvanceExternalStageMovesForwardOnly(t *testing.T) {
	state := &v1.WorkloadExternalExecution{}
	change, ok := AdvanceExternalStage(state, v1.ExternalStageQueued, "", stageT0, false)
	assert.Assert(t, ok)
	// No stage was recorded, so none is left.
	assert.Equal(t, change, ExternalStageChange{})

	change, ok = AdvanceExternalStage(state, v1.ExternalStageWaitingNode, "QueuedAtSite", stageT0.Add(time.Minute), false)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{Left: v1.ExternalStageQueued, Spent: time.Minute})
	assert.Equal(t, state.Stage, v1.ExternalStageWaitingNode)
	assert.Equal(t, state.StageReason, "QueuedAtSite")
	assert.Equal(t, state.StageSince.Time, stageT0.Add(time.Minute))

	// A late event of an earlier stage changes nothing.
	_, ok = AdvanceExternalStage(state, v1.ExternalStageQueued, "", stageT0.Add(2*time.Minute), false)
	assert.Assert(t, !ok)
	assert.Equal(t, state.Stage, v1.ExternalStageWaitingNode)

	// A missed event: running is entered directly, and only the stage left is observed.
	change, ok = AdvanceExternalStage(state, v1.ExternalStageRunning, "", stageT0.Add(5*time.Minute), false)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{Left: v1.ExternalStageWaitingNode, Spent: 4 * time.Minute})
	assert.Equal(t, state.StageReason, "")
}

func TestAdvanceExternalStageSameStageUpdatesReasonOnly(t *testing.T) {
	since := metav1.NewTime(stageT0)
	state := &v1.WorkloadExternalExecution{Stage: v1.ExternalStageWaitingNode, StageSince: &since, StageReason: "QueuedAtSite"}
	_, ok := AdvanceExternalStage(state, v1.ExternalStageWaitingNode, "QueuedAtSite", stageT0.Add(time.Hour), false)
	assert.Assert(t, !ok)

	change, ok := AdvanceExternalStage(state, v1.ExternalStageWaitingNode, "AccountLimit", stageT0.Add(time.Hour), false)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{})
	assert.Equal(t, state.StageReason, "AccountLimit")
	assert.Equal(t, state.StageSince.Time, stageT0)
}

// A redispatch starts again at queued from any stage.
func TestAdvanceExternalStageResetStartsAgain(t *testing.T) {
	since := metav1.NewTime(stageT0)
	state := &v1.WorkloadExternalExecution{Stage: v1.ExternalStageRunning, StageSince: &since}
	change, ok := AdvanceExternalStage(state, v1.ExternalStageQueued, "", stageT0.Add(time.Hour), true)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{Left: v1.ExternalStageRunning, Spent: time.Hour})
	assert.Equal(t, state.Stage, v1.ExternalStageQueued)
}

func TestAdvanceExternalStageIgnoresUnknownStageAndNilState(t *testing.T) {
	_, ok := AdvanceExternalStage(nil, v1.ExternalStageQueued, "", stageT0, false)
	assert.Assert(t, !ok)
	state := &v1.WorkloadExternalExecution{}
	_, ok = AdvanceExternalStage(state, "pod-1", "", stageT0, true)
	assert.Assert(t, !ok)
	_, ok = AdvanceExternalStage(state, "", "", stageT0, true)
	assert.Assert(t, !ok)
	assert.Equal(t, state.Stage, "")
}

// An object written before stages were recorded holds an unknown stage: any stage is
// entered from it, and nothing is observed for it.
func TestAdvanceExternalStageFromObjectWithoutStage(t *testing.T) {
	state := &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	change, ok := AdvanceExternalStage(state, v1.ExternalStageStarting, "", stageT0, false)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{})
	assert.Equal(t, state.Stage, v1.ExternalStageStarting)

	// A stage without a start time is left without an observation.
	state = &v1.WorkloadExternalExecution{Stage: v1.ExternalStageStarting}
	change, ok = AdvanceExternalStage(state, v1.ExternalStageRunning, "", stageT0, false)
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{})
}

func TestRestartExternalStageLeavesStageOfSameName(t *testing.T) {
	since := metav1.NewTime(stageT0)
	state := &v1.WorkloadExternalExecution{Stage: v1.ExternalStageWaitingNode, StageSince: &since, StageReason: "QueuedAtSite"}
	change := RestartExternalStage(state, v1.ExternalStageWaitingNode, "", stageT0.Add(time.Hour))
	assert.Equal(t, change, ExternalStageChange{Left: v1.ExternalStageWaitingNode, Spent: time.Hour})
	assert.Equal(t, state.Stage, v1.ExternalStageWaitingNode)
	assert.Assert(t, state.StageSince.Time.Equal(stageT0.Add(time.Hour)))
	assert.Equal(t, state.StageReason, "")

	assert.Equal(t, RestartExternalStage(state, "unknown-stage", "", stageT0), ExternalStageChange{})
	assert.Equal(t, RestartExternalStage(nil, v1.ExternalStageQueued, "", stageT0), ExternalStageChange{})
	assert.Equal(t, state.Stage, v1.ExternalStageWaitingNode)
}

func TestClearExternalStage(t *testing.T) {
	_, ok := ClearExternalStage(&v1.WorkloadExternalExecution{}, stageT0)
	assert.Assert(t, !ok)

	since := metav1.NewTime(stageT0)
	state := &v1.WorkloadExternalExecution{Stage: v1.ExternalStageReleasing, StageSince: &since}
	change, ok := ClearExternalStage(state, stageT0.Add(30*time.Second))
	assert.Assert(t, ok)
	assert.Equal(t, change, ExternalStageChange{Left: v1.ExternalStageReleasing, Spent: 30 * time.Second})
	assert.DeepEqual(t, *state, v1.WorkloadExternalExecution{})
}

func TestExternalStagePatchSendsNullForEmpty(t *testing.T) {
	patch := ExternalStagePatch(&v1.WorkloadExternalExecution{Stage: v1.ExternalStageQueued})
	assert.Equal(t, patch["stage"], v1.ExternalStageQueued)
	assert.Assert(t, patch["stageSince"] == nil)
	assert.Assert(t, patch["stageReason"] == nil)
	assert.Equal(t, len(ExternalStagePatch(nil)), 3)
}

func TestSameAndCopyExternalStage(t *testing.T) {
	since := metav1.NewTime(stageT0)
	a := &v1.WorkloadExternalExecution{Stage: v1.ExternalStageQueued, StageSince: &since}
	assert.Assert(t, !SameExternalStage(a, nil))
	assert.Assert(t, SameExternalStage(nil, &v1.WorkloadExternalExecution{PlacementMode: "x"}))

	b := &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	CopyExternalStage(b, a)
	assert.Assert(t, SameExternalStage(a, b))
	assert.Equal(t, b.PlacementMode, v1.ExternalPlacementKubeScheduler)
	CopyExternalStage(b, nil)
	assert.Assert(t, SameExternalStage(b, nil))
}

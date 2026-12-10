/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package utils

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

// ExternalStageChange is a change of the stage fields of a WorkloadExternalExecution.
// Left is the stage the workload left and Spent the time it spent there; Left is empty
// when the change only updates the reason, or when no stage with a start time was recorded.
type ExternalStageChange struct {
	Left  string
	Spent time.Duration
}

// AdvanceExternalStage moves state to stage, entered at, with reason, and reports whether
// the stage fields changed. Within a dispatch generation a stage only moves forward: a
// stage that is not later than the recorded one is ignored, so a late event that tells of
// an earlier stage changes nothing, and stages skipped by a missed event are not entered.
// The same stage only updates its reason, keeping its start time. reset allows any move,
// for a workload that starts a new dispatch generation.
func AdvanceExternalStage(state *v1.WorkloadExternalExecution, stage, reason string,
	at time.Time, reset bool) (ExternalStageChange, bool) {
	if state == nil || v1.ExternalStageRank(stage) == 0 {
		return ExternalStageChange{}, false
	}
	if stage == state.Stage {
		if reason == state.StageReason {
			return ExternalStageChange{}, false
		}
		state.StageReason = reason
		return ExternalStageChange{}, true
	}
	if !reset && v1.ExternalStageRank(stage) < v1.ExternalStageRank(state.Stage) {
		return ExternalStageChange{}, false
	}
	change := leaveExternalStage(state, at)
	since := metav1.NewTime(at)
	state.Stage = stage
	state.StageSince = &since
	state.StageReason = reason
	return change, true
}

// RestartExternalStage leaves the recorded stage and enters stage at, even when the two
// have the same name, for a workload that starts a new dispatch generation.
func RestartExternalStage(state *v1.WorkloadExternalExecution, stage, reason string,
	at time.Time) ExternalStageChange {
	if state == nil || v1.ExternalStageRank(stage) == 0 {
		return ExternalStageChange{}
	}
	change := leaveExternalStage(state, at)
	since := metav1.NewTime(at)
	state.Stage = stage
	state.StageSince = &since
	state.StageReason = reason
	return change
}

// ClearExternalStage removes the stage of a workload that has left the last one, and
// reports whether there was one to remove.
func ClearExternalStage(state *v1.WorkloadExternalExecution, at time.Time) (ExternalStageChange, bool) {
	if state == nil || (state.Stage == "" && state.StageSince == nil && state.StageReason == "") {
		return ExternalStageChange{}, false
	}
	change := leaveExternalStage(state, at)
	state.Stage = ""
	state.StageSince = nil
	state.StageReason = ""
	return change, true
}

// ObserveExternalStageChange records the time a workload spent in the stage it left.
// Call it once the change has been written.
func ObserveExternalStageChange(w *v1.Workload, change ExternalStageChange) {
	if w == nil || change.Left == "" {
		return
	}
	jmmetrics.ObserveExternalStage(v1.GetClusterId(w), w.Spec.Workspace, change.Left, change.Spent)
}

func leaveExternalStage(state *v1.WorkloadExternalExecution, at time.Time) ExternalStageChange {
	if v1.ExternalStageRank(state.Stage) == 0 || state.StageSince == nil || state.StageSince.IsZero() {
		return ExternalStageChange{}
	}
	spent := at.Sub(state.StageSince.Time)
	if spent < 0 {
		spent = 0
	}
	return ExternalStageChange{Left: state.Stage, Spent: spent}
}

// SameExternalStage reports whether a and b hold the same stage fields.
func SameExternalStage(a, b *v1.WorkloadExternalExecution) bool {
	var as, bs v1.WorkloadExternalExecution
	if a != nil {
		as = *a
	}
	if b != nil {
		bs = *b
	}
	return as.Stage == bs.Stage && as.StageReason == bs.StageReason && as.StageSince.Equal(bs.StageSince)
}

// CopyExternalStage sets the stage fields of dst to those of src; a nil src clears them.
func CopyExternalStage(dst, src *v1.WorkloadExternalExecution) {
	if dst == nil {
		return
	}
	if src == nil {
		dst.Stage, dst.StageSince, dst.StageReason = "", nil, ""
		return
	}
	dst.Stage, dst.StageReason = src.Stage, src.StageReason
	dst.StageSince = src.StageSince.DeepCopy()
}

// ExternalStagePatch returns the stage fields of state as the externalExecution member of
// a status merge patch. An empty field is sent as null so that the merge removes it.
func ExternalStagePatch(state *v1.WorkloadExternalExecution) map[string]any {
	patch := map[string]any{"stage": nil, "stageSince": nil, "stageReason": nil}
	if state == nil {
		return patch
	}
	if state.Stage != "" {
		patch["stage"] = state.Stage
	}
	if state.StageSince != nil {
		patch["stageSince"] = state.StageSince.DeepCopy()
	}
	if state.StageReason != "" {
		patch["stageReason"] = state.StageReason
	}
	return patch
}

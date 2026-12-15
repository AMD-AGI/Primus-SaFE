/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logparser

import (
	"regexp"
	"testing"
)

func compiled(id int64, name, subtype, pattern string, priority int) *CompiledPattern {
	return &CompiledPattern{
		ID:         id,
		Name:       name,
		Subtype:    subtype,
		Pattern:    regexp.MustCompile(pattern),
		PatternStr: pattern,
		Priority:   priority,
		Confidence: 1.0,
	}
}

// Event patterns used to be stored in a map keyed by subtype and matched by
// ranging over it, so when two subtypes both matched a line, which one won was
// decided by Go's randomised map order and priority was ignored. That was
// invisible while a match only produced a log line; it decides what lands in
// training_events now.
func TestMatchTrainingEventPrefersPriorityAndIsStable(t *testing.T) {
	r := &Registry{
		trainingEventPatterns: []*CompiledPattern{
			// Load order is the registry's DB order: priority ascending.
			compiled(1, "specific", "start_training", `\[before the start of training step\]`, 10),
			compiled(2, "generic", "end_training", `(?i)training`, 50),
		},
	}

	const line = "[before the start of training step] datetime: 2026-01-01 00:00:00"
	for i := 0; i < 100; i++ {
		subtype, m := r.MatchTrainingEvent(line)
		if m == nil {
			t.Fatal("expected a match")
		}
		if subtype != "start_training" {
			t.Fatalf("run %d resolved to %q, want the higher-priority start_training", i, subtype)
		}
		if m.EventSubtype != subtype {
			t.Fatalf("MatchResult subtype %q disagrees with returned %q", m.EventSubtype, subtype)
		}
	}
}

func TestMatchCheckpointEventReturnsSubtypeAndGroups(t *testing.T) {
	r := &Registry{
		checkpointPatterns: []*CompiledPattern{
			compiled(1, "megatron-save", "save", `saving checkpoint at iteration\s+(?P<iteration>\d+)`, 10),
			compiled(2, "megatron-load", "load", `(?i)successfully loaded checkpoint from (?P<path>\S+)`, 10),
		},
	}

	subtype, m := r.MatchCheckpointEvent("saving checkpoint at iteration    1000 to /ckpt")
	if m == nil {
		t.Fatal("expected a match")
	}
	if subtype != "save" {
		t.Errorf("subtype = %q, want save", subtype)
	}
	if m.Groups["iteration"] != "1000" {
		t.Errorf("iteration = %q, want 1000", m.Groups["iteration"])
	}

	if _, m := r.MatchCheckpointEvent("nothing of interest here"); m != nil {
		t.Error("expected no match for an unrelated line")
	}
}

// A pattern row with no subtype still compiles and matches; the handler is what
// decides such a match cannot be turned into an event.
func TestMatchEventWithoutSubtype(t *testing.T) {
	r := &Registry{
		trainingEventPatterns: []*CompiledPattern{
			compiled(1, "unlabelled", "", `training started`, 10),
		},
	}
	subtype, m := r.MatchTrainingEvent("training started")
	if m == nil {
		t.Fatal("expected a match")
	}
	if subtype != "" {
		t.Errorf("subtype = %q, want empty", subtype)
	}
}

// Every subtype the seeded patterns use must map to an event type, or those
// events would be stored under a raw subtype string instead of the canonical
// vocabulary.
func TestSeededSubtypesAreMapped(t *testing.T) {
	for _, tc := range seedCases() {
		var subtype string
		switch tc.name {
		case "megatron-training-start", "generic-training-start":
			subtype = "start_training"
		case "megatron-training-end", "generic-training-end":
			subtype = "end_training"
		case "megatron-checkpoint-save", "deepspeed-checkpoint-save", "huggingface-checkpoint-save":
			subtype = "save"
		case "megatron-checkpoint-load", "generic-checkpoint-load":
			subtype = "load"
		default:
			continue
		}
		if _, ok := eventTypes[subtype]; !ok {
			t.Errorf("seeded pattern %q uses subtype %q, which has no event type", tc.name, subtype)
		}
	}
}

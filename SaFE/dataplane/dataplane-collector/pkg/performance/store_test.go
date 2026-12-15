/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package performance

import (
	"testing"
	"time"
)

// The fingerprint is what keeps training_events from growing on every replay,
// so it has to be stable across deliveries of the same line and different for
// events that only differ inside the message or in when they were written.
func TestEventFingerprint(t *testing.T) {
	const (
		workload = "f8c0abc4-a34e-48a6-9cb1-8a7c10a0df5a"
		node     = "node-01"
	)
	save1000 := "saving checkpoint at iteration    1000 to /ckpt"
	save2000 := "saving checkpoint at iteration    2000 to /ckpt"
	at := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)

	base := EventFingerprint(workload, node, EventTypeCheckpointSave, save1000, at)

	t.Run("stable across redelivery", func(t *testing.T) {
		if again := EventFingerprint(workload, node, EventTypeCheckpointSave, save1000, at); again != base {
			t.Error("the same line produced two fingerprints, so a replay would insert a duplicate")
		}
	})

	t.Run("differs by iteration in the message", func(t *testing.T) {
		if other := EventFingerprint(workload, node, EventTypeCheckpointSave, save2000, at); other == base {
			t.Error("two checkpoints collapsed into one event")
		}
	})

	t.Run("differs by the second of the line, and leaves out an unknown time", func(t *testing.T) {
		if other := EventFingerprint(workload, node, EventTypeCheckpointSave, save1000, at.Add(time.Second)); other == base {
			t.Error("the same text a second later collapsed into one event")
		}
		if again := EventFingerprint(workload, node, EventTypeCheckpointSave, save1000, at.Add(time.Millisecond)); again != base {
			t.Error("the time is taken finer than the second")
		}
		if EventFingerprint(workload, node, EventTypeCheckpointSave, save1000, time.Time{}) == base {
			t.Error("no time and a time share a fingerprint")
		}
	})

	t.Run("differs by workload", func(t *testing.T) {
		if other := EventFingerprint("other-workload", node, EventTypeCheckpointSave, save1000, at); other == base {
			t.Error("two workloads share an event")
		}
	})

	t.Run("differs by node", func(t *testing.T) {
		if other := EventFingerprint(workload, "other-node", EventTypeCheckpointSave, save1000, at); other == base {
			t.Error("two nodes share an event")
		}
	})

	t.Run("differs by event type", func(t *testing.T) {
		if other := EventFingerprint(workload, node, EventTypeCheckpointLoad, save1000, at); other == base {
			t.Error("a save and a load share an event")
		}
	})

	// The column is CHAR(64); a shorter value would be space-padded and stop
	// comparing equal.
	t.Run("is a full sha256 hex digest", func(t *testing.T) {
		if len(base) != 64 {
			t.Errorf("fingerprint length = %d, want 64", len(base))
		}
	})
}

// Separator collisions would let two different events share a fingerprint.
func TestEventFingerprintSeparatesFields(t *testing.T) {
	a := EventFingerprint("ab", "c", EventTypeStartTrain, "m", time.Time{})
	b := EventFingerprint("a", "bc", EventTypeStartTrain, "m", time.Time{})
	if a == b {
		t.Error("field boundaries are not respected, adjacent fields ran together")
	}
}

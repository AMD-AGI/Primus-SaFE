/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package performance

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
)

func TestUpsertMergesThePointsOfOneIteration(t *testing.T) {
	sqlDB := dbtest.Open(t)
	db := NewDB(sqlDB)
	ctx := context.Background()
	first := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)

	if err := db.Upsert(ctx, &Record{WorkloadID: "w1", NodeName: "node-01", DataSource: DataSourceLog, Iteration: 10,
		Serial: 1, Performance: map[string]any{"loss": 2.5}, CreatedAt: first.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Upsert(ctx, &Record{WorkloadID: "w1", DataSource: DataSourceLog, Iteration: 10, Serial: 1,
		Performance: map[string]any{"tflops": 300.0}, CreatedAt: first}); err != nil {
		t.Fatal(err)
	}
	// No time: now, which is later than the stored one and so does not move it.
	if err := db.Upsert(ctx, &Record{WorkloadID: "w1", DataSource: DataSourceLog, Iteration: 10, Serial: 1,
		Performance: map[string]any{"lr": 1e-5}}); err != nil {
		t.Fatal(err)
	}

	var raw []byte
	var created time.Time
	var rows int
	if err := sqlDB.QueryRow(`SELECT performance, created_at, (SELECT COUNT(*) FROM training_performance)
		FROM training_performance WHERE workload_id = 'w1'`).Scan(&raw, &created, &rows); err != nil {
		t.Fatal(err)
	}
	var perf map[string]float64
	if err := json.Unmarshal(raw, &perf); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || len(perf) != 3 || perf["loss"] != 2.5 || perf["tflops"] != 300 {
		t.Errorf("%d rows, performance %v", rows, perf)
	}
	if !created.Equal(first) {
		t.Errorf("created_at = %v, want the earliest, %v", created, first)
	}
}

func TestUpsertAndInsertEventRefuseWhatCannotBeStored(t *testing.T) {
	db := NewDB(dbtest.Open(t))
	ctx := context.Background()
	if err := db.Upsert(ctx, &Record{WorkloadID: "w1", Performance: map[string]any{"bad": make(chan int)}}); err == nil {
		t.Error("an unencodable performance was stored")
	}
	if err := db.InsertEvent(ctx, &Event{WorkloadID: "w1"}); err == nil {
		t.Error("an event without a type was stored")
	}

	closed := dbtest.Open(t)
	_ = closed.Close()
	cdb := NewDB(closed)
	if err := cdb.Upsert(ctx, &Record{WorkloadID: "w1", Performance: map[string]any{}}); err == nil {
		t.Error("upsert on a closed database succeeded")
	}
	if err := cdb.InsertEvent(ctx, &Event{WorkloadID: "w1", EventType: EventTypeStartTrain}); err == nil {
		t.Error("insert on a closed database succeeded")
	}
	if _, err := cdb.ListEnabledPatterns(ctx); err == nil {
		t.Error("pattern list on a closed database succeeded")
	}
	cdb.IncrementPatternHit(ctx, 1)
}

func TestInsertEventIgnoresARedelivery(t *testing.T) {
	sqlDB := dbtest.Open(t)
	db := NewDB(sqlDB)
	ctx := context.Background()
	msg := "saving checkpoint at iteration 1000 to /ckpt"
	ev := func() *Event {
		return &Event{WorkloadID: "w1", NodeName: "node-01", EventType: EventTypeCheckpointSave,
			Details:     map[string]string{"iteration": "1000"},
			Fingerprint: EventFingerprint("w1", "node-01", EventTypeCheckpointSave, msg)}
	}
	for i := 0; i < 2; i++ {
		if err := db.InsertEvent(ctx, ev()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var details []byte
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(details::text)::bytea FROM training_events`).Scan(&n, &details); err != nil {
		t.Fatal(err)
	}
	if n != 1 || string(details) != `{"iteration": "1000"}` {
		t.Errorf("%d events, details %s", n, details)
	}
}

func TestPatternsAreListedByPriorityAndCounted(t *testing.T) {
	sqlDB := dbtest.Open(t)
	db := NewDB(sqlDB)
	ctx := context.Background()

	patterns, err := db.ListEnabledPatterns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(patterns) == 0 {
		t.Fatal("the migration seeds no enabled pattern")
	}
	for i := 1; i < len(patterns); i++ {
		if patterns[i].Priority < patterns[i-1].Priority {
			t.Fatalf("patterns are not in priority order at %d", i)
		}
	}

	since := time.Now().Add(time.Hour)
	if changed, err := db.HasPatternChanges(ctx, since); err != nil || changed {
		t.Errorf("changes after %v: %v, %v", since, changed, err)
	}
	if changed, err := db.HasPatternChanges(ctx, time.Time{}); err != nil || !changed {
		t.Errorf("changes since ever: %v, %v", changed, err)
	}

	db.IncrementPatternHit(ctx, patterns[0].ID)
	db.IncrementPatternHit(ctx, patterns[0].ID)
	var hits int
	if err := sqlDB.QueryRow(`SELECT hit_count FROM training_log_pattern WHERE id = $1`, patterns[0].ID).Scan(&hits); err != nil || hits != 2 {
		t.Errorf("hit_count = %d, %v", hits, err)
	}
}

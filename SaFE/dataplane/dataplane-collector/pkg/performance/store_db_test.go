/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package performance

import (
	"context"
	"encoding/json"
	"errors"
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
	if _, err := db.InsertEvent(ctx, &Event{WorkloadID: "w1"}); err == nil {
		t.Error("an event without a type was stored")
	}

	closed := dbtest.Open(t)
	_ = closed.Close()
	cdb := NewDB(closed)
	if err := cdb.Upsert(ctx, &Record{WorkloadID: "w1", Performance: map[string]any{}}); err == nil {
		t.Error("upsert on a closed database succeeded")
	}
	if _, err := cdb.InsertEvent(ctx, &Event{WorkloadID: "w1", EventType: EventTypeStartTrain}); err == nil {
		t.Error("insert on a closed database succeeded")
	}
	if _, err := cdb.ListEnabledPatterns(ctx); err == nil {
		t.Error("pattern list on a closed database succeeded")
	}
	if err := cdb.AddPatternHits(ctx, 1, 1); err == nil {
		t.Error("hit count on a closed database succeeded")
	}
	if _, err := cdb.WorkloadOfPod(ctx, "pod", ""); err == nil || errors.Is(err, ErrUnknownPod) {
		t.Errorf("pod lookup on a closed database: %v", err)
	}
	if _, err := cdb.RunSerial(ctx, "w1", "run"); err == nil {
		t.Error("run serial on a closed database succeeded")
	}
}

func TestInsertEventIgnoresARedelivery(t *testing.T) {
	sqlDB := dbtest.Open(t)
	db := NewDB(sqlDB)
	ctx := context.Background()
	msg := "saving checkpoint at iteration 1000 to /ckpt"
	ev := func() *Event {
		return &Event{WorkloadID: "w1", NodeName: "node-01", EventType: EventTypeCheckpointSave,
			Details:     map[string]string{"iteration": "1000"},
			Fingerprint: EventFingerprint("w1", "node-01", EventTypeCheckpointSave, msg, time.Time{})}
	}
	for i, want := range []bool{true, false} {
		if inserted, err := db.InsertEvent(ctx, ev()); err != nil || inserted != want {
			t.Fatalf("delivery %d: inserted %v, %v", i, inserted, err)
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
		prev, cur := patterns[i-1], patterns[i]
		if cur.Priority < prev.Priority || (cur.Priority == prev.Priority && cur.ID < prev.ID) {
			t.Fatalf("patterns are not in priority and id order at %d", i)
		}
	}

	if err := db.AddPatternHits(ctx, patterns[0].ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := db.AddPatternHits(ctx, patterns[0].ID, 3); err != nil {
		t.Fatal(err)
	}
	var hits int
	if err := sqlDB.QueryRow(`SELECT hit_count FROM training_log_pattern WHERE id = $1`, patterns[0].ID).Scan(&hits); err != nil || hits != 5 {
		t.Errorf("hit_count = %d, %v", hits, err)
	}
}

// A pod is resolved to its root workload by uid, or by name without one; a name two workloads' pods share,
// or a pod not recorded, is not.
func TestWorkloadOfPodResolvesTheRoot(t *testing.T) {
	sqlDB := dbtest.Open(t)
	db := NewDB(sqlDB)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO workload (uid, infra_type, kind, name, namespace) VALUES ('root', 'kubernetes', 'PyTorchJob', 'job', 'a'),
		  ('other', 'kubernetes', 'PyTorchJob', 'job', 'b')`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid)
		  VALUES ('child', 'kubernetes', 'Pod', 'job-0', 'a', 'root', 'root')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state)
		  VALUES ('pod-a', 'kubernetes', 'job-0', 'a', 'RUNNING'), ('pod-b', 'kubernetes', 'job-0', 'b', 'RUNNING')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid)
		  VALUES ('kubernetes', 'pod-a', 'child'), ('kubernetes', 'pod-a', 'root'), ('kubernetes', 'pod-b', 'other')`,
	} {
		if _, err := sqlDB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if root, err := db.WorkloadOfPod(ctx, "pod-a", "ignored"); err != nil || root != "root" {
		t.Errorf("by uid: %q, %v", root, err)
	}
	if _, err := db.WorkloadOfPod(ctx, "", "job-0"); !errors.Is(err, ErrUnknownPod) {
		t.Errorf("a name of two workloads' pods: %v", err)
	}
	if _, err := db.WorkloadOfPod(ctx, "missing", ""); !errors.Is(err, ErrUnknownPod) {
		t.Errorf("an unknown pod: %v", err)
	}
}

// A W&B run keeps the serial of its points, a new run takes the next, and no run id is serial 1.
func TestRunSerialKeepsRunsApart(t *testing.T) {
	db := NewDB(dbtest.Open(t))
	ctx := context.Background()
	serial := func(run string) int {
		t.Helper()
		n, err := db.RunSerial(ctx, "w1", run)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	store := func(run string, n int) {
		t.Helper()
		if err := db.Upsert(ctx, &Record{WorkloadID: "w1", DataSource: DataSourceWandB, Iteration: 1, Serial: n,
			Performance: map[string]any{"run_id": run, "loss": 1.0}}); err != nil {
			t.Fatal(err)
		}
	}
	if serial("") != 1 || serial("r1") != 1 {
		t.Fatal("the first run is not serial 1")
	}
	store("r1", 1)
	if serial("r1") != 1 || serial("r2") != 2 {
		t.Errorf("r1 %d, r2 %d", serial("r1"), serial("r2"))
	}
	store("r2", 2)
	if serial("r2") != 2 || serial("r3") != 3 {
		t.Errorf("r2 %d, r3 %d", serial("r2"), serial("r3"))
	}
}

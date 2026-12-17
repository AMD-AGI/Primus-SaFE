/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"
)

func scratchStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("DATAPLANE_TEST_DSN")
	if dsn == "" {
		t.Skip("DATAPLANE_TEST_DSN not set; skipping database-backed test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	for _, stmt := range []string{
		`DROP SCHEMA IF EXISTS container_event_scratch CASCADE`,
		`CREATE SCHEMA container_event_scratch`,
		`SET search_path TO container_event_scratch`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS container_event_scratch CASCADE`)
	})
	return &Store{db: db}
}

// TestUpsertKeepsOneRowPerEvent: every count update of a pending pod's
// FailedScheduling event used to add a row; it now moves the one row on.
func TestUpsertKeepsOneRowPerEvent(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	// A table from before event_uid existed, holding a row without one.
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE container_event (
    id BIGSERIAL PRIMARY KEY, namespace VARCHAR(256) NOT NULL, pod_name VARCHAR(256) NOT NULL,
    pod_uid VARCHAR(128), container_name VARCHAR(256), event_type VARCHAR(32) NOT NULL, reason VARCHAR(128),
    message TEXT, first_timestamp TIMESTAMPTZ NOT NULL, last_timestamp TIMESTAMPTZ NOT NULL, count INT DEFAULT 1,
    source_host VARCHAR(256), source_component VARCHAR(128), involved_uid VARCHAR(128), involved_kind VARCHAR(64),
    involved_name VARCHAR(256), created_at TIMESTAMPTZ DEFAULT NOW())`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO container_event (namespace, pod_name, event_type, first_timestamp, last_timestamp)
VALUES ('team', 'old', 'Warning', NOW(), NOW())`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.EnsureSchema(ctx); err != nil {
			t.Fatalf("ensure schema, pass %d: %v", i+1, err)
		}
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := func(count int32, last time.Duration, msg string) ContainerEvent {
		return ContainerEvent{EventUID: "ev-1", Namespace: "team", PodName: "p", PodUID: "pod-1", EventType: "Warning",
			Reason: "FailedScheduling", Message: msg, FirstTimestamp: t0, LastTimestamp: t0.Add(last), Count: count}
	}
	// Two states of the event in one batch, then a later one, then a stale
	// replay of an early one.
	for _, batch := range [][]ContainerEvent{
		{ev(1, 0, "0/8 nodes"), ev(2, time.Minute, "0/8 nodes available")},
		{ev(28, 30*time.Minute, "0/8 nodes available: insufficient gpu")},
		{func() ContainerEvent {
			e := ev(3, 2*time.Minute, "stale")
			e.EventType, e.Reason = "Normal", "Scheduled"
			return e
		}()},
	} {
		if err := s.BatchInsert(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	var (
		rows        int
		count       int32
		first, last time.Time
		msg         string
		typ, reason string
	)
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(count), MIN(first_timestamp), MAX(last_timestamp), MAX(message), MAX(event_type), MAX(reason)
FROM container_event WHERE event_uid = 'ev-1'`).Scan(&rows, &count, &first, &last, &msg, &typ, &reason); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || count != 28 || !first.Equal(t0) || !last.Equal(t0.Add(30*time.Minute)) || msg != "0/8 nodes available: insufficient gpu" ||
		typ != "Warning" || reason != "FailedScheduling" {
		t.Errorf("rows %d count %d first %s last %s message %q type %s reason %s", rows, count, first, last, msg, typ, reason)
	}

	// Events without a uid insert as before; old rows stay.
	if err := s.BatchInsert(ctx, []ContainerEvent{{Namespace: "team", PodName: "q", EventType: "Normal", FirstTimestamp: t0, LastTimestamp: t0}}); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM container_event`).Scan(&total); err != nil || total != 3 {
		t.Errorf("rows = %d, %v", total, err)
	}
}

// TestUpsertFillsThePodColumnsOnce: a controller event first written without its pod uid gets it from a later
// state of the event, and a pod column once set is never replaced.
func TestUpsertFillsThePodColumnsOnce(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := func(count int32, podName, podUID string) ContainerEvent {
		return ContainerEvent{EventUID: "ev-sts", Namespace: "team", PodName: podName, PodUID: podUID, EventType: "Normal",
			Reason: "SuccessfulCreate", Message: "create Pod web-0 in StatefulSet web successful", InvolvedKind: "StatefulSet",
			InvolvedName: "web", FirstTimestamp: t0, LastTimestamp: t0.Add(time.Duration(count) * time.Minute), Count: count}
	}
	for _, e := range []ContainerEvent{ev(1, "web-0", ""), ev(2, "web-0", "uid-1"), ev(3, "web-0", "uid-2"), ev(4, "", "")} {
		if err := s.BatchInsert(ctx, []ContainerEvent{e}); err != nil {
			t.Fatal(err)
		}
	}
	var podName, podUID string
	if err := s.db.QueryRowContext(ctx, `SELECT pod_name, pod_uid FROM container_event WHERE event_uid = 'ev-sts'`).
		Scan(&podName, &podUID); err != nil {
		t.Fatal(err)
	}
	if podName != "web-0" || podUID != "uid-1" {
		t.Errorf("pod_name %q pod_uid %q, want web-0 and the first uid", podName, podUID)
	}
}

func TestDeleteOlderThan(t *testing.T) {
	s := scratchStore(t)
	ctx := context.Background()
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var events []ContainerEvent
	for i := 0; i < retentionBatch+3; i++ {
		events = append(events, ContainerEvent{EventUID: "old-" + strconv.Itoa(i), Namespace: "team", PodName: "p",
			EventType: "Normal", FirstTimestamp: now.Add(-40 * 24 * time.Hour), LastTimestamp: now.Add(-31 * 24 * time.Hour)})
	}
	for start := 0; start < len(events); start += 1000 {
		end := min(start+1000, len(events))
		if err := s.BatchInsert(ctx, events[start:end]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.BatchInsert(ctx, []ContainerEvent{{EventUID: "fresh", Namespace: "team", PodName: "p", EventType: "Normal",
		FirstTimestamp: now.Add(-40 * 24 * time.Hour), LastTimestamp: now.Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	n, err := s.DeleteOlderThan(ctx, now.Add(-30*24*time.Hour))
	if err != nil || n != int64(retentionBatch+3) {
		t.Fatalf("deleted %d, %v", n, err)
	}
	var left string
	if err := s.db.QueryRowContext(ctx, `SELECT string_agg(event_uid, ',') FROM container_event`).Scan(&left); err != nil || left != "fresh" {
		t.Errorf("left = %q, %v", left, err)
	}
}

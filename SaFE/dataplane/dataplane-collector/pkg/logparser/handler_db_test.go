/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logparser

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

// seededHandler is a handler over a database holding the seeded patterns, loaded.
func seededHandler(t *testing.T) (*Handler, *Registry, *sql.DB) {
	t.Helper()
	sqlDB := dbtest.Open(t)
	perfDB := performance.NewDB(sqlDB)
	registry := NewRegistry(perfDB, time.Hour)
	if err := registry.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	return NewHandler(registry, perfDB), registry, sqlDB
}

func postLogs(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.HandleLogs(rec, httptest.NewRequest(http.MethodPost, "/api/v1/logs/training", strings.NewReader(body)))
	return rec
}

func TestHandleLogsStoresPerformanceAndEvents(t *testing.T) {
	h, _, sqlDB := seededHandler(t)
	lines := []LogRequest{
		{WorkloadUID: "w1", NodeName: "node-01", Timestamp: 1765260000.5, Message: "\x1b[32m iteration       10/    1000 | consumed samples:          160 | " +
			"elapsed time per iteration (ms): 3162.6 | learning rate: 1.500E-05 | global batch size:    16 | lm loss: 1.084637E+01 | loss scale: 1.0 |\x1b[0m"},
		{WorkloadUID: "w1", NodeName: "node-01", Message: "saving checkpoint at iteration    1000 to /ckpt/iter_0001000"},
		{WorkloadUID: "w1", NodeName: "node-01", Message: "node-01:1234:1300 [0] NCCL INFO Channel 00/0 : 0[0] -> 1[1] via P2P"},
		{WorkloadUID: "w1", Message: "an ordinary line"},
		{WorkloadUID: "", Message: "iteration 1/ 2 | lm loss: 1.0"},
	}
	body, _ := json.Marshal(BatchLogRequest{Logs: lines})
	rec := postLogs(t, h, string(body))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"received":5,"matched":2,"failed":0}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}

	var raw []byte
	var iteration int
	var source, node string
	if err := sqlDB.QueryRow(`SELECT iteration, data_source, node_name, performance FROM training_performance WHERE workload_id = 'w1'`).
		Scan(&iteration, &source, &node, &raw); err != nil {
		t.Fatal(err)
	}
	var perf map[string]float64
	_ = json.Unmarshal(raw, &perf)
	if iteration != 10 || source != performance.DataSourceLog || node != "node-01" || perf["loss"] != 10.84637 {
		t.Errorf("iteration %d, source %s, node %s, performance %v", iteration, source, node, perf)
	}
	var events int
	var eventType string
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(event_type) FROM training_events WHERE workload_id = 'w1'`).Scan(&events, &eventType); err != nil {
		t.Fatal(err)
	}
	if events != 1 || eventType != performance.EventTypeCheckpointSave {
		t.Errorf("%d events, type %s", events, eventType)
	}

	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/api/v1/logs/stats", nil))
	if !strings.Contains(stats.Body.String(), "received_total: 5\nmatched_total: 2\nfailed_total: 0\n") {
		t.Errorf("stats %q", stats.Body.String())
	}
}

// Lines posted over HTTP count their patterns' hits in memory, which the registry's tick writes: a
// point each time, an event once however often it is delivered. A body over the server's limit is
// answered 413.
func TestHandleLogsOverHTTPCountsHitsAndRefusesALargeBody(t *testing.T) {
	h, registry, sqlDB := seededHandler(t)
	srv := httptest.NewServer(http.MaxBytesHandler(http.HandlerFunc(h.HandleLogs), 4096))
	defer srv.Close()
	line := func(i int) string {
		body, _ := json.Marshal(BatchLogRequest{Logs: []LogRequest{{WorkloadUID: "w1", Message: fmt.Sprintf(
			" iteration %8d/    1000 | consumed samples:          160 | elapsed time per iteration (ms): 3162.6 | lm loss: 1.0E+01 |", i)}}})
		return string(body)
	}
	checkpoint, _ := json.Marshal(BatchLogRequest{Logs: []LogRequest{{WorkloadUID: "w1", Timestamp: 1765260000,
		Message: "saving checkpoint at iteration    1000 to /ckpt/iter_0001000"}}})
	for _, body := range []string{line(1), line(2), line(3), string(checkpoint), string(checkpoint)} {
		resp, err := http.Post(srv.URL, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	hits := func() int {
		t.Helper()
		var n int
		if err := sqlDB.QueryRow(`SELECT COALESCE(SUM(hit_count), 0) FROM training_log_pattern`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := hits(); n != 0 {
		t.Fatalf("hit_count written in the request path: %d", n)
	}
	registry.flushHits(context.Background())
	if n := hits(); n != 4 {
		t.Fatalf("hit_count total %d, want 4", n)
	}

	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"logs":[`+strings.Repeat(" ", 8192)+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the limit: status %d", resp.StatusCode)
	}
}

func TestHandleLogsRefusesABadBody(t *testing.T) {
	h, _, _ := seededHandler(t)
	if rec := postLogs(t, h, `{"logs":`); rec.Code != http.StatusBadRequest {
		t.Errorf("status %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.HandleLogs(rec, httptest.NewRequest(http.MethodPost, "/", errReader{}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unreadable body: status %d", rec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }

// A write that fails stops the batch and is answered 503, with the lines from it on counted as failed.
func TestHandleLogsAnswers503WhenAWriteFails(t *testing.T) {
	h, _, sqlDB := seededHandler(t)
	_ = sqlDB.Close()
	body, _ := json.Marshal(BatchLogRequest{Logs: []LogRequest{
		{WorkloadUID: "w1", Message: "an ordinary line"},
		{WorkloadUID: "w1", Message: " iteration       10/    1000 | consumed samples:          160 | elapsed time per iteration (ms): 3162.6 | lm loss: 1.0E+01 |"},
		{WorkloadUID: "w1", Message: "saving checkpoint at iteration    1000 to /ckpt/iter_0001000"},
	}})
	rec := postLogs(t, h, string(body))
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != `{"received":3,"matched":0,"failed":2}` ||
		rec.Header().Get("Retry-After") != retryAfterFailedWrite {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/api/v1/logs/stats", nil))
	if !strings.Contains(stats.Body.String(), "failed_total: 2") {
		t.Errorf("stats %q", stats.Body.String())
	}
	event, _ := json.Marshal(BatchLogRequest{Logs: []LogRequest{{WorkloadUID: "w1", Message: "saving checkpoint at iteration    1000 to /ckpt/iter_0001000"}}})
	if rec := postLogs(t, h, string(event)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a failed event write: %d %s", rec.Code, rec.Body.String())
	}
}

func TestProcessLogRecordsAnOperatorSubtype(t *testing.T) {
	h, _, sqlDB := seededHandler(t)
	ctx := context.Background()
	if _, err := sqlDB.Exec(`INSERT INTO training_log_pattern (name, pattern, pattern_type, event_subtype, priority, confidence, source)
		VALUES ('custom', 'EVAL DONE', 'training_event', 'eval_done', 1, 0.9, 'user'),
		       ('nosub', 'NO SUBTYPE', 'training_event', NULL, 2, 0.9, 'user')`); err != nil {
		t.Fatal(err)
	}
	if err := h.registry.load(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.processLog(ctx, &LogRequest{WorkloadUID: "w2", Message: "EVAL DONE step 5"}); !ok || err != nil {
		t.Fatalf("the operator's pattern: %v, %v", ok, err)
	}
	if ok, err := h.processLog(ctx, &LogRequest{WorkloadUID: "w2", Message: "NO SUBTYPE here"}); !ok || err != nil {
		t.Fatalf("a pattern without a subtype: %v, %v", ok, err)
	}
	if ok, _ := h.processLog(ctx, &LogRequest{WorkloadUID: "w2", Message: "nothing"}); ok {
		t.Error("an ordinary line matched")
	}
	var types []string
	rows, err := sqlDB.Query(`SELECT event_type FROM training_events WHERE workload_id = 'w2'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		types = append(types, s)
	}
	if len(types) != 1 || types[0] != "eval_done" {
		t.Errorf("event types %v, want only eval_done", types)
	}
}

func TestRegistryReloadsChangedPatterns(t *testing.T) {
	sqlDB := dbtest.Open(t)
	registry := NewRegistry(performance.NewDB(sqlDB), 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		registry.Start(ctx)
		close(done)
	}()
	waitFor(t, func() bool { return registry.IsBlacklisted("Downloading x") })
	if registry.MatchPerformance("MYSTEP 7 loss=0.5") != nil {
		t.Fatal("a pattern not yet added matched")
	}

	if _, err := sqlDB.Exec(`INSERT INTO training_log_pattern (name, pattern, pattern_type, priority, confidence, source, updated_at)
		VALUES ('mine', 'MYSTEP (?P<iteration>\d+) loss=(?P<loss>[0-9.]+)', 'performance', 1, 0.9, 'user', NOW() - INTERVAL '1 day'),
		       ('theirs', 'THEIRSTEP (?P<iteration>\d+) loss=(?P<loss>[0-9.]+)', 'performance', 1, 0.9, 'user', NOW() - INTERVAL '1 day'),
		       ('broken', '(unclosed', 'performance', 2, 0.9, 'user', NOW())`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return registry.MatchPerformance("MYSTEP 7 loss=0.5") != nil })

	// A disable and a delete that leave updated_at alone go as well.
	if _, err := sqlDB.Exec(`UPDATE training_log_pattern SET enabled = FALSE WHERE name = 'mine'`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return registry.MatchPerformance("MYSTEP 7 loss=0.5") == nil })
	if _, err := sqlDB.Exec(`DELETE FROM training_log_pattern WHERE name = 'theirs'`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return registry.MatchPerformance("THEIRSTEP 7 loss=0.5") == nil })

	// The hits counted before shutdown are written as it stops.
	var id int64
	if err := sqlDB.QueryRow(`SELECT id FROM training_log_pattern WHERE pattern_type = 'blacklist' ORDER BY id LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	registry.CountHit(id)
	cancel()
	<-done
	var hits int
	if err := sqlDB.QueryRow(`SELECT hit_count FROM training_log_pattern WHERE id = $1`, id).Scan(&hits); err != nil || hits != 1 {
		t.Errorf("hits written at shutdown: %d, %v", hits, err)
	}
}

// Patterns of one priority keep the order of their ids.
func TestRegistryOrdersPatternsOfOnePriorityById(t *testing.T) {
	sqlDB := dbtest.Open(t)
	if _, err := sqlDB.Exec(`INSERT INTO training_log_pattern (name, pattern, pattern_type, priority, confidence, source)
		VALUES ('first', 'SAME (?P<loss>[0-9.]+)', 'performance', 0, 0.9, 'user'),
		       ('second', 'SAME (?P<lr>[0-9.]+)', 'performance', 0, 0.9, 'user')`); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry(performance.NewDB(sqlDB), time.Hour)
	if err := registry.load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := registry.MatchPerformance("SAME 0.5"); m == nil || m.Groups["loss"] != "0.5" {
		t.Errorf("match %+v, want the first pattern's", m)
	}
}

// The hits of a failed write wait for the next tick.
func TestRegistryKeepsTheHitsOfAFailedWrite(t *testing.T) {
	sqlDB := dbtest.Open(t)
	_ = sqlDB.Close()
	registry := NewRegistry(performance.NewDB(sqlDB), time.Hour)
	registry.CountHit(7)
	registry.CountHit(7)
	registry.flushHits(context.Background())
	if registry.hits[7] != 2 {
		t.Errorf("hits after a failed write: %v", registry.hits)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRegistryKeepsGoingWhenTheDatabaseFails(t *testing.T) {
	sqlDB := dbtest.Open(t)
	_ = sqlDB.Close()
	registry := NewRegistry(performance.NewDB(sqlDB), 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	registry.Start(ctx)
	if registry.MatchPerformance("anything") != nil {
		t.Error("a registry without patterns matched")
	}
}

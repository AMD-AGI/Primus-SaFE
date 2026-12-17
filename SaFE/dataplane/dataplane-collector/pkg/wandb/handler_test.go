/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package wandb

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

func newHandler(t *testing.T) (*Handler, *sql.DB) {
	t.Helper()
	sqlDB := dbtest.Open(t)
	return NewHandler(performance.NewDB(sqlDB)), sqlDB
}

func post(h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	return rec
}

// points returns the W&B points of a workload as serial/iteration -> performance.
func points(t *testing.T, sqlDB *sql.DB, workload string) map[[2]int]map[string]any {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT serial, iteration, performance FROM training_performance WHERE workload_id = $1 AND data_source = 'wandb'`, workload)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[[2]int]map[string]any{}
	for rows.Next() {
		var serial, it int
		var raw []byte
		if err := rows.Scan(&serial, &it, &raw); err != nil {
			t.Fatal(err)
		}
		var perf map[string]any
		_ = json.Unmarshal(raw, &perf)
		out[[2]int{serial, it}] = perf
	}
	return out
}

// trainerPod records a pod of a child of a root workload.
func trainerPod(t *testing.T, sqlDB *sql.DB, root, podUID, podName string) {
	t.Helper()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace) VALUES ($1, 'kubernetes', 'PyTorchJob', $1, 'team-a')`, []any{root}},
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid)
		  VALUES ($1 || '-pod', 'kubernetes', 'Pod', $2, 'team-a', $1, $1)`, []any{root, podName}},
		{`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state) VALUES ($1, 'kubernetes', $2, 'team-a', 'RUNNING')`, []any{podUID, podName}},
		{`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', $1, $2 || '-pod')`, []any{podUID, root}},
	} {
		if _, err := sqlDB.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func TestHandleLogsStoresEachStepWithItsRun(t *testing.T) {
	h, sqlDB := newHandler(t)
	rec := post(h.HandleLogs, `{"workload_uid":"w1","run_id":"r1","logs":[
		{"step":1,"data":{"loss":2.5,"lr":0.001}},
		{"step":2,"data":{}},
		{"step":3,"data":{"loss":2.1}}]}`)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"received":3,"stored":2,"failed":0}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got := points(t, sqlDB, "w1")
	if len(got) != 2 || got[[2]int{1, 1}]["loss"] != 2.5 || got[[2]int{1, 1}]["run_id"] != "r1" || got[[2]int{1, 3}]["step"] != 3.0 {
		t.Errorf("points %v", got)
	}

	// A second run of the workload keeps its points apart, the first goes on where it was.
	post(h.HandleLogs, `{"workload_uid":"w1","run_id":"r2","logs":[{"step":1,"data":{"loss":9}}]}`)
	post(h.HandleLogs, `{"workload_uid":"w1","run_id":"r1","logs":[{"step":4,"data":{"loss":2}}]}`)
	got = points(t, sqlDB, "w1")
	if got[[2]int{1, 1}]["loss"] != 2.5 || got[[2]int{2, 1}]["loss"] != 9.0 || got[[2]int{1, 4}]["loss"] != 2.0 {
		t.Errorf("points of two runs %v", got)
	}
}

// Two new runs of a workload whose first requests come together get two serials, before either has
// written; a run seen once keeps its serial without a lookup; points without a run id go to serial 0.
func TestRunSerialsOfRunsThatStartTogether(t *testing.T) {
	h, sqlDB := newHandler(t)
	ctx := context.Background()
	serials := make(chan int, 8)
	var wg sync.WaitGroup
	for _, run := range []string{"a", "b", "c", "d"} {
		wg.Add(1)
		go func(run string) {
			defer wg.Done()
			serial, err := h.runSerial(ctx, "w1", run)
			if err != nil {
				t.Error(err)
			}
			serials <- serial
		}(run)
	}
	wg.Wait()
	close(serials)
	seen := map[int]bool{}
	for s := range serials {
		seen[s] = true
	}
	if len(seen) != 4 || !seen[1] || !seen[4] {
		t.Errorf("serials of four new runs: %v", seen)
	}
	if serial, err := h.runSerial(ctx, "w1", ""); err != nil || serial != 0 {
		t.Errorf("no run id: %d, %v", serial, err)
	}

	// A run seen keeps its serial from memory; a new handler finds it in its points.
	a, _ := h.runSerial(ctx, "w1", "a")
	_ = sqlDB.Close()
	if again, err := h.runSerial(ctx, "w1", "a"); err != nil || again != a {
		t.Errorf("a run seen, with the database closed: %d, %v", again, err)
	}
	h2, sqlDB2 := newHandler(t)
	post(h2.HandleLogs, `{"workload_uid":"w2","run_id":"r1","logs":[{"step":1,"data":{"loss":1}}]}`)
	fresh := NewHandler(performance.NewDB(sqlDB2))
	if serial, err := fresh.runSerial(ctx, "w2", "r1"); err != nil || serial != 1 {
		t.Errorf("a run with points, after a restart: %d, %v", serial, err)
	}
	if serial, err := fresh.runSerial(ctx, "w2", "r2"); err != nil || serial != 2 {
		t.Errorf("a new run after it: %d, %v", serial, err)
	}
}

// Without a workload uid the points go to the root workload of the pod, by uid or by name; a request
// naming nothing is answered 400, one whose pod is not known 404.
func TestHandlersResolveThePodToItsWorkload(t *testing.T) {
	h, sqlDB := newHandler(t)
	trainerPod(t, sqlDB, "job-1", "pod-1", "trainer-0")
	for _, body := range []string{
		`{"pod_uid":"pod-1","logs":[{"step":1,"data":{"loss":1}}]}`,
		`{"pod_name":"trainer-0","logs":[{"step":2,"data":{"loss":1}}]}`,
	} {
		if rec := post(h.HandleLogs, body); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := post(h.HandleMetrics, `{"pod_uid":"pod-1","metrics":[{"name":"acc","value":0.9,"step":3}]}`); rec.Code != http.StatusOK {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body.String())
	}
	if got := points(t, sqlDB, "job-1"); len(got) != 3 {
		t.Errorf("points of the root %v", got)
	}
	for _, fn := range []http.HandlerFunc{h.HandleLogs, h.HandleMetrics} {
		if rec := post(fn, `{"logs":[{"step":1,"data":{"loss":1}}]}`); rec.Code != http.StatusBadRequest {
			t.Errorf("no ids: %d", rec.Code)
		}
		if rec := post(fn, `{"pod_uid":"missing"}`); rec.Code != http.StatusNotFound {
			t.Errorf("an unknown pod: %d", rec.Code)
		}
	}
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_performance WHERE workload_id IN ('', 'pod-1', 'trainer-0', 'missing')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d points under a pod or no id, %v", n, err)
	}
}

func TestHandleMetricsStoresOneMetricPerStep(t *testing.T) {
	h, sqlDB := newHandler(t)
	rec := post(h.HandleMetrics, `{"workload_uid":"w2","run_id":"r","metrics":[{"name":"loss","value":1.5,"step":4},{"name":"acc","value":0.9,"step":4}]}`)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"received":2,"stored":2,"failed":0}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got := points(t, sqlDB, "w2")
	if len(got) != 1 || got[[2]int{1, 4}]["loss"] != 1.5 || got[[2]int{1, 4}]["acc"] != 0.9 || got[[2]int{1, 4}]["run_id"] != "r" {
		t.Errorf("points %v", got)
	}

	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/", nil))
	if stats.Body.String() != "received_total: 2\nstored_total: 2\nfailed_total: 0\n" {
		t.Errorf("stats %q", stats.Body.String())
	}
}

// A bad body is answered 400 or 413; a write the database fails, 503 with the points counted as failed.
func TestHandlersRefuseABadBodyAndAnswer503OnAFailedWrite(t *testing.T) {
	h, sqlDB := newHandler(t)
	for _, fn := range []http.HandlerFunc{h.HandleLogs, h.HandleMetrics} {
		if rec := post(fn, `{`); rec.Code != http.StatusBadRequest {
			t.Errorf("bad JSON: status %d", rec.Code)
		}
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest(http.MethodPost, "/", errReader{}))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("unreadable body: status %d", rec.Code)
		}
		rec = httptest.NewRecorder()
		http.MaxBytesHandler(fn, 8).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"workload_uid":"w"}`)))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("a body over the limit: status %d", rec.Code)
		}
	}
	_ = sqlDB.Close()
	for _, tc := range []struct {
		fn   http.HandlerFunc
		body string
		want string
	}{
		{h.HandleLogs, `{"workload_uid":"w","logs":[{"step":1,"data":{"loss":1}},{"step":2,"data":{"loss":1}}]}`, `{"received":2,"stored":0,"failed":2}`},
		{h.HandleMetrics, `{"workload_uid":"w","metrics":[{"name":"loss","value":1,"step":1}]}`, `{"received":1,"stored":0,"failed":1}`},
		{h.HandleLogs, `{"workload_uid":"w","run_id":"r","logs":[{"step":1,"data":{"loss":1}}]}`, ""},
		{h.HandleMetrics, `{"pod_uid":"p","metrics":[{"name":"loss","value":1,"step":1}]}`, ""},
	} {
		rec := post(tc.fn, tc.body)
		if rec.Code != http.StatusServiceUnavailable || (tc.want != "" && rec.Body.String() != tc.want) ||
			rec.Header().Get("Retry-After") != retryAfterFailedWrite {
			t.Errorf("%s on a closed database: %d %s %v", tc.body, rec.Code, rec.Body.String(), rec.Header())
		}
	}
	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(stats.Body.String(), "failed_total: 5\n") {
		t.Errorf("stats %q", stats.Body.String())
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }

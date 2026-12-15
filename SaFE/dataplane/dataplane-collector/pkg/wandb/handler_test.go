/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package wandb

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

// points returns the W&B points of a workload as iteration -> performance.
func points(t *testing.T, sqlDB *sql.DB, workload string) map[int]map[string]any {
	t.Helper()
	rows, err := sqlDB.Query(`SELECT iteration, performance FROM training_performance WHERE workload_id = $1 AND data_source = 'wandb'`, workload)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int]map[string]any{}
	for rows.Next() {
		var it int
		var raw []byte
		if err := rows.Scan(&it, &raw); err != nil {
			t.Fatal(err)
		}
		var perf map[string]any
		_ = json.Unmarshal(raw, &perf)
		out[it] = perf
	}
	return out
}

func TestHandleLogsStoresEachStepWithItsRun(t *testing.T) {
	h, sqlDB := newHandler(t)
	rec := post(h.HandleLogs, `{"workload_uid":"w1","run_id":"r1","logs":[
		{"step":1,"data":{"loss":2.5,"lr":0.001}},
		{"step":2,"data":{}},
		{"step":3,"data":{"loss":2.1}}]}`)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"received":3,"stored":3}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got := points(t, sqlDB, "w1")
	if len(got) != 2 || got[1]["loss"] != 2.5 || got[1]["run_id"] != "r1" || got[3]["step"] != 3.0 {
		t.Errorf("points %v", got)
	}
}

func TestHandleLogsFallsBackToThePod(t *testing.T) {
	h, sqlDB := newHandler(t)
	post(h.HandleLogs, `{"pod_uid":"pod-1","logs":[{"step":1,"data":{"loss":1}}]}`)
	post(h.HandleLogs, `{"pod_name":"trainer-0","logs":[{"step":1,"data":{"loss":1}}]}`)
	if len(points(t, sqlDB, "pod-1")) != 1 || len(points(t, sqlDB, "trainer-0")) != 1 {
		t.Error("a payload without a workload uid was not stored under its pod")
	}
}

func TestHandleMetricsStoresOneMetricPerStep(t *testing.T) {
	h, sqlDB := newHandler(t)
	rec := post(h.HandleMetrics, `{"pod_uid":"pod-2","metrics":[{"name":"loss","value":1.5,"step":4},{"name":"acc","value":0.9,"step":4}]}`)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"received":2,"stored":2}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	got := points(t, sqlDB, "pod-2")
	if len(got) != 1 || got[4]["loss"] != 1.5 || got[4]["acc"] != 0.9 {
		t.Errorf("points %v", got)
	}

	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/", nil))
	if stats.Body.String() != "received_total: 2\nstored_total: 2\n" {
		t.Errorf("stats %q", stats.Body.String())
	}
}

func TestHandlersRefuseABadBodyAndCountFailedWrites(t *testing.T) {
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
	if rec := post(h.HandleLogs, `{"workload_uid":"w","logs":[{"step":1,"data":{"loss":1}}]}`); rec.Body.String() != `{"received":1,"stored":0}` {
		t.Errorf("logs on a closed database: %s", rec.Body.String())
	}
	if rec := post(h.HandleMetrics, `{"workload_uid":"w","metrics":[{"name":"loss","value":1,"step":1}]}`); rec.Body.String() != `{"received":1,"stored":0}` {
		t.Errorf("metrics on a closed database: %s", rec.Body.String())
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, http.ErrBodyReadAfterClose }

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// catIndices answers _cat/indices/<prefix>* with the names in byPrefix.
func catIndices(byPrefix map[string][]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.RawPath+r.URL.Path, "*") || strings.Contains(r.URL.RawPath, "%2A") {
			http.Error(w, "the wildcard is escaped: "+r.URL.String(), http.StatusBadRequest)
			return
		}
		prefix := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/_cat/indices/"), "*")
		rows := []map[string]string{}
		for _, n := range byPrefix[prefix] {
			rows = append(rows, map[string]string{"index": n})
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mustJSON(rows))
	}
}

func TestRetention(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`SELECT MIN\(last_timestamp\) FROM container_event`).
		WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(time.Date(2026, 11, 10, 3, 4, 5, 0, time.UTC)))
	mock.ExpectQuery(`SELECT MIN\(created_at\) FROM workload`).WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(nil))
	os := newOpenSearch(fakeStore(t, catIndices(map[string][]string{
		"node-":           {"node-2026.11.10", "node-2026.12.09"},
		"dmesg-":          {"dmesg-2026.11.20"},
		"process-events-": {"process-events-2026.12.01"},
	})))

	rec := send(t, newTestAPI(t, testConfig(), Stores{Postgres: pg, OpenSearch: os}), http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"items": []any{
			map[string]any{"class": "metrics", "store": "victoriametrics", "retention": "30d", "retention_seconds": 2592000, "status": "not_checked"},
			map[string]any{"class": "container_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-10T00:00:00.000Z"},
			map[string]any{"class": "kernel_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-20T00:00:00.000Z"},
			map[string]any{"class": "service_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok"},
			map[string]any{"class": "process_logs", "store": "opensearch", "retention": "14d", "retention_seconds": 1209600, "status": "ok", "earliest": "2026-12-01T00:00:00.000Z"},
			map[string]any{"class": "k8s_events", "store": "postgres", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-10T03:04:05.000Z"},
			map[string]any{"class": "workload_records", "store": "postgres", "retention": "", "retention_seconds": 0, "status": "ok"},
		},
		"server_time": testServerTime,
	})
}

func TestRetentionSurvivesAStoreThatIsDown(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`container_event`).WillReturnError(errors.New("connection refused"))
	mock.ExpectQuery(`FROM workload`).WillReturnError(errors.New("connection refused"))

	rec := send(t, newTestAPI(t, testConfig(), Stores{Postgres: pg}), http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 whatever the stores do", rec.Code)
	}
	for _, it := range decode(t, rec)["items"].([]any) {
		item := it.(map[string]any)
		want := RetentionUnavailable
		if item["class"] == ClassMetrics {
			want = RetentionNotChecked
		}
		if item["status"] != want {
			t.Errorf("%v: status = %v, want %s", item["class"], item["status"], want)
		}
		if want == RetentionUnavailable && !strings.HasPrefix(item["error"].(string), item["store"].(string)+": ") {
			t.Errorf("%v: error = %v, want one naming the store", item["class"], item["error"])
		}
	}
}

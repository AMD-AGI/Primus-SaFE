/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"errors"
	"io"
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

// processNodesAnswer is OpenSearch's answer to the nodes query: a node that dropped records, one that did not, and a
// bucket without a time, which is left out.
const processNodesAnswer = `{"timed_out":false,"_shards":{"total":14,"successful":14,"skipped":0,"failed":0},` + processNodesAggs

// processNodesAggs are the aggregations of processNodesAnswer.
const processNodesAggs = `"aggregations":{"nodes":{"buckets":[
	{"key":"node-02","doc_count":9,"last":{"value":1796801400000},"recent":{"doc_count":9,"drops":{"doc_count":2,"dropped":{"value":412},"last":{"value":1796798460000}}}},
	{"key":"node-01","doc_count":3,"last":{"value":1796801398000},"recent":{"doc_count":3,"drops":{"doc_count":0,"dropped":{"value":0},"last":{"value":null}}}},
	{"key":"ghost","doc_count":0,"last":{"value":null},"recent":{"doc_count":0,"drops":{"doc_count":0,"dropped":{"value":0},"last":{"value":null}}}}
]}}}`

// retentionStore answers _cat/indices from byPrefix and a search with search.
func retentionStore(byPrefix map[string][]string, search http.HandlerFunc) http.HandlerFunc {
	cat := catIndices(byPrefix)
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_search") {
			search(w, r)
			return
		}
		cat(w, r)
	}
}

func TestRetention(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`SELECT MIN\(last_timestamp\) FROM container_event`).
		WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(time.Date(2026, 11, 10, 3, 4, 5, 0, time.UTC)))
	mock.ExpectQuery(`SELECT MIN\(created_at\) FROM workload`).WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(nil))
	var searched, body string
	os := newOpenSearch(fakeStore(t, retentionStore(map[string][]string{
		"node-":           {"node-2026.11.10", "node-2026.12.09"},
		"dmesg-":          {"dmesg-2026.11.20"},
		"process-events-": {"process-events-2026.12.01"},
	}, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		searched, body = r.URL.Path, string(raw)
		_, _ = io.WriteString(w, processNodesAnswer)
	})))

	cfg := testConfig()
	cfg.Logs.SearchTimeout = 20 * time.Second
	rec := send(t, newTestAPI(t, cfg, Stores{Postgres: pg, OpenSearch: os}), http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"items": []any{
			map[string]any{"class": "metrics", "store": "victoriametrics", "retention": "30d", "retention_seconds": 2592000, "status": "not_checked"},
			map[string]any{"class": "container_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-10T00:00:00.000Z"},
			map[string]any{"class": "kernel_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-20T00:00:00.000Z"},
			map[string]any{"class": "service_logs", "store": "opensearch", "retention": "30d", "retention_seconds": 2592000, "status": "ok"},
			map[string]any{"class": "process_logs", "store": "opensearch", "retention": "14d", "retention_seconds": 1209600, "status": "ok", "earliest": "2026-12-01T00:00:00.000Z",
				"nodes": map[string]any{"window": "24h", "items": []any{
					map[string]any{"node": "node-01", "last_record_at": "2026-12-09T07:29:58.000Z", "dropped": 0},
					map[string]any{"node": "node-02", "last_record_at": "2026-12-09T07:30:00.000Z", "dropped": 412, "last_dropped_at": "2026-12-09T06:41:00.000Z"},
				}}},
			map[string]any{"class": "k8s_events", "store": "postgres", "retention": "30d", "retention_seconds": 2592000, "status": "ok", "earliest": "2026-11-10T03:04:05.000Z"},
			map[string]any{"class": "workload_records", "store": "postgres", "retention": "", "retention_seconds": 0, "status": "ok"},
		},
		"server_time": testServerTime,
	})
	if searched != "/process-events-*/_search" {
		t.Errorf("the nodes are read from %s", searched)
	}
	for _, part := range []string{`"field":"node_name.keyword"`, `"gte":"2026-12-08T07:20:00.123Z"`,
		`"sum":{"field":"rate_limit_info.number_of_dropped_process_events"}`, `"timeout":"20000ms"`} {
		if !strings.Contains(body, part) {
			t.Errorf("the nodes query has no %s: %s", part, body)
		}
	}
}

// The nodes of the process records are left out when they cannot be read, or only in part; the class is still
// answered.
func TestRetentionWithoutTheProcessNodes(t *testing.T) {
	answer := func(head string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, head+processNodesAggs) }
	}
	for name, search := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"sum of a keyword"}`, http.StatusBadRequest)
		},
		"not decoded": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"aggregations":[]}`) },
		"timed out":   answer(`{"timed_out":true,"_shards":{"total":14,"successful":14,"skipped":0,"failed":0},`),
		"a shard failed": answer(`{"timed_out":false,"_shards":{"total":14,"successful":13,"skipped":0,"failed":1,` +
			`"failures":[{"shard":3,"index":"process-events-2026.12.01","reason":{"type":"node_not_connected_exception"}}]},`),
	} {
		pg, mock := mockPostgres(t)
		mock.MatchExpectationsInOrder(false)
		mock.ExpectQuery(`container_event`).WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(nil))
		mock.ExpectQuery(`FROM workload`).WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(nil))
		os := newOpenSearch(fakeStore(t, retentionStore(map[string][]string{"process-events-": {"process-events-2026.12.01"}}, search)))
		rec := send(t, newTestAPI(t, testConfig(), Stores{Postgres: pg, OpenSearch: os}), http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, "")
		for _, it := range decode(t, rec)["items"].([]any) {
			item := it.(map[string]any)
			if item["class"] != ClassProcessLogs {
				continue
			}
			if _, ok := item["nodes"]; ok || item["status"] != RetentionOK {
				t.Errorf("%s: %v", name, item)
			}
		}
	}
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestDailyIndices(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	for _, tc := range []struct {
		name       string
		start, end string
		want       []string
	}{
		{"one day", "2026-12-09T01:00:00Z", "2026-12-09T23:59:59Z", []string{"node-2026.12.09"}},
		{"across midnight", "2026-12-08T22:00:00Z", "2026-12-09T02:00:00Z", []string{"node-2026.12.08", "node-2026.12.09"}},
		{"an instant", "2026-12-09T00:00:00Z", "2026-12-09T00:00:00Z", []string{"node-2026.12.09"}},
		{"days are UTC", "2026-12-09T07:00:00+08:00", "2026-12-09T09:00:00+08:00", []string{"node-2026.12.08", "node-2026.12.09"}},
		{"across a month and a year", "2026-12-30T12:00:00Z", "2027-01-02T00:00:00Z",
			[]string{"node-2026.12.30", "node-2026.12.31", "node-2027.01.01", "node-2027.01.02"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DailyIndices("node-", DefaultIndexDateFormat, at(tc.start), at(tc.end)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("indices = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEarliestIndexDay(t *testing.T) {
	names := []string{"node-2026.12.09", "node-exporter-config", "node-2026.11.30", "node-2026.12.01", "nodeX-2020.01.01"}
	got, ok := earliestIndexDay(names, "node-", DefaultIndexDateFormat)
	if !ok || !got.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("earliest = %v, %v", got, ok)
	}
	if _, ok := earliestIndexDay([]string{"node-exporter-config"}, "node-", DefaultIndexDateFormat); ok {
		t.Error("an index without a day was read as one")
	}
}

type searchCall struct {
	path, query, user, pass, body string
}

func searchStore(t *testing.T, status int, answer string, calls *[]searchCall) string {
	var mu sync.Mutex
	return fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*calls = append(*calls, searchCall{path: r.URL.Path, query: r.URL.RawQuery, user: user, pass: pass, body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	})
}

func TestLogSearch(t *testing.T) {
	var calls []searchCall
	answer := `{"took":3,"timed_out":false,"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`
	a := newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, answer, &calls))})

	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerSaFEAPIServer,
		`{"kind":"container","start":"2026-12-08T22:00:00Z","end":"2026-12-09T02:00:00Z","body":{"size":5,"query":{"match_all":{}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"kind": "container", "start": "2026-12-08T22:00:00.000Z", "end": "2026-12-09T02:00:00.000Z",
		"indices":     []string{"node-2026.12.08", "node-2026.12.09"},
		"result":      json.RawMessage(answer),
		"server_time": testServerTime,
	})
	want := searchCall{path: "/node-2026.12.08,node-2026.12.09/_search", query: "allow_no_indices=true&ignore_unavailable=true",
		user: "reader", pass: "pw", body: `{"query":{"match_all":{}},"size":5}`}
	if len(calls) != 1 || calls[0] != want {
		t.Errorf("calls = %+v, want %+v", calls, want)
	}
}

// canonicalJSON re-encodes a JSON document with its object keys sorted, as the search body is sent.
func canonicalJSON(b []byte) string {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "invalid: " + string(b)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

func TestLogSearchCapsTheRangeAtTheKindsMax(t *testing.T) {
	var calls []searchCall
	a := newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, `{}`, &calls))})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent,
		`{"kind":"process","start":"2026-01-01T00:00:00Z","end":"2026-12-09T12:00:00Z","body":{}}`)
	body := decode(t, rec)
	if body["start"] != "2026-11-25T12:00:00.000Z" {
		t.Errorf("start = %v, want 14 days before end", body["start"])
	}
	indices := body["indices"].([]any)
	if len(indices) != 15 || indices[0] != "process-events-2026.11.25" || indices[14] != "process-events-2026.12.09" {
		t.Errorf("indices = %v", indices)
	}
}

func TestLogSearchRejectsBadRequests(t *testing.T) {
	var calls []searchCall
	a := newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, `{}`, &calls))})
	for _, body := range []string{
		`{"kind":"audit","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z","body":{}}`,
		`{"kind":"","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z","body":{}}`,
		`{"kind":"kernel","end":"2026-12-09T01:00:00Z","body":{}}`,
		`{"kind":"kernel","start":"2026-12-09T00:00:00Z","body":{}}`,
		`{"kind":"kernel","start":"yesterday","end":"2026-12-09T01:00:00Z","body":{}}`,
		`{"kind":"kernel","start":"2026-12-09T02:00:00Z","end":"2026-12-09T01:00:00Z","body":{}}`,
		`{"kind":"kernel","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z"}`,
		`{"kind":"kernel","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z","body":"/_all/_delete_by_query"}`,
		`{"kind":"kernel","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z","body":[1]}`,
		`{"uri":"/node-*/_search","body":{}}`,
		`not json`,
	} {
		rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerSaFEAPIServer, body)
		wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	}
	if len(calls) != 0 {
		t.Errorf("a rejected request reached OpenSearch: %+v", calls)
	}
}

func TestLogSearchStoreAnswers(t *testing.T) {
	req := `{"kind":"kernel","start":"2026-12-09T00:00:00Z","end":"2026-12-09T01:00:00Z","body":{"query":{"range":{"@timestamp":{"gte":"yesterday"}}}}}`
	var calls []searchCall

	bad := newOpenSearch(searchStore(t, http.StatusBadRequest, `{"error":{"type":"parse_exception","reason":"failed to parse date field [yesterday]"},"status":400}`, &calls))
	rec := send(t, newTestAPI(t, testConfig(), Stores{OpenSearch: bad}), http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent, req)
	e := wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "opensearch")
	if !strings.Contains(e["message"].(string), "failed to parse date field [yesterday]") {
		t.Errorf("message = %v, want OpenSearch's reason", e["message"])
	}

	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		down := newOpenSearch(searchStore(t, status, `{}`, &calls))
		rec := send(t, newTestAPI(t, testConfig(), Stores{OpenSearch: down}), http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent, req)
		wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, "opensearch")
	}

	rec = send(t, newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch("http://127.0.0.1:1")}), http.MethodPost,
		"/dataplane/v1/logs/search", CallerDebugAgent, req)
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, "opensearch")
}

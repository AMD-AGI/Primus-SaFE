/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCheckSearchBodyRefusesWhatReadsElsewhereOrRunsScripts(t *testing.T) {
	deep := strings.Repeat(`{"bool":{"must":[`, 40) + `{"match_all":{}}` + strings.Repeat(`]}}`, 40)
	for body, want := range map[string]string{
		`{"query":{"script":{"script":"1"}}}`:                                           "scripts are not allowed",
		`{"query":{"function_score":{"script_score":{"script":{"source":"1"}}}}}`:       "scripts are not allowed",
		`{"script_fields":{"x":{"script":"1"}}}`:                                        "body.script_fields is not allowed",
		`{"runtime_mappings":{"x":{"type":"long"}}}`:                                    "body.runtime_mappings is not allowed",
		`{"query":{"bool":{"filter":[{"runtime_mappings":{}}]}}}`:                       "runtime fields are not allowed",
		`{"query":{"terms":{"user":{"index":"secrets","id":"1","path":"p"}}}}`:          "a terms lookup reads other documents",
		`{"query":{"more_like_this":{"like":[{"_index":"secrets","_id":"1"}]}}}`:        "more_like_this reads other documents",
		`{"query":{"percolate":{"field":"q","index":"x","id":"1"}}}`:                    "percolate reads other documents",
		`{"query":{"geo_shape":{"loc":{"indexed_shape":{"index":"shapes","id":"1"}}}}}`: "an indexed shape reads other documents",
		`{"profile":true}`:                      "body.profile is not allowed",
		`{"size":10001}`:                        "from + size must be between 0 and 10000",
		`{"from":9000,"size":1001}`:             "from + size must be between 0 and 10000",
		`{"size":-1}`:                           "from + size",
		`{"size":"10"}`:                         "size must be a number",
		`{"size":1.5}`:                          "size must be an integer",
		`{"aggs":{"a":{"scripted_metric":{}}}}`: "aggregation scripted_metric is not allowed",
		`{"aggs":{"a":{"terms":{"field":"f","size":1001}}}}`: "terms.size must be at most 1000",
		`{"aggs":[1]}`:     "body.aggs must be an object of aggregations",
		`{"aggs":{"a":1}}`: "body.aggs.a must be an object",
		`{"aggs":{"a":{"terms":{"field":"f"},"aggs":{"b":{"terms":{"field":"g"},"aggs":{"c":{"terms":{"field":"h"},"aggs":{"d":{"max":{"field":"x"}}}}}}}}}}`: "nest deeper than 3 levels",
		`{"aggregations":{"a":{"terms":{"field":"f","size":"x"}}}}`: "size must be a number",
		`{"query":` + deep + `}`:                                    "nests deeper than 64 levels",
		`not json`:                                                  "a JSON object",
		`null`:                                                      "a JSON object",
		`{} {}`:                                                     "one JSON object",
	} {
		_, err := checkSearchBody([]byte(body), 0)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", body, err, want)
		}
	}
}

func TestCheckSearchBodyAdmitsLogQueriesAndSetsTheTimeout(t *testing.T) {
	body := `{"query":{"bool":{"filter":[{"terms":{"kubernetes.pod_name.keyword":["a","b"]}},{"range":{"@timestamp":{"gte":"now-1h"}}}]}},
		"sort":[{"@timestamp":"desc"}],"size":100,"from":0,"_source":["log"],"search_after":[1],"track_total_hits":true,"timeout":"1h",
		"aggs":{"by_pod":{"terms":{"field":"kubernetes.pod_name.keyword","size":20,"order":{"_count":"desc"}},"meta":{"x":1},
		"aggregations":{"per_minute":{"date_histogram":{"field":"@timestamp","fixed_interval":"1m"}}}}}}`
	out, err := checkSearchBody([]byte(body), 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["timeout"] != "20000ms" {
		t.Errorf("timeout = %v, want the server's 20000ms in place of the caller's", got["timeout"])
	}
	if got["size"] != float64(100) || got["track_total_hits"] != true {
		t.Errorf("the body changed: %s", out)
	}

	out, err = checkSearchBody([]byte(`{"timeout":"1h","query":{"match_all":{}}}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "timeout") {
		t.Errorf("without a server timeout the caller's is dropped too: %s", out)
	}
}

func TestLogSearchRefusesAHostileBodyBeforeOpenSearch(t *testing.T) {
	var calls []searchCall
	a := newTestAPI(t, testConfig(), Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, `{}`, &calls))})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent,
		`{"kind":"container","start":"2026-12-08T22:00:00Z","end":"2026-12-09T02:00:00Z","body":{"query":{"script":{"script":"1"}}}}`)
	wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	if len(calls) != 0 {
		t.Errorf("OpenSearch was called: %+v", calls)
	}
}

func TestLogSearchSendsTheServerTimeout(t *testing.T) {
	var calls []searchCall
	cfg := testConfig()
	cfg.Logs.SearchTimeout = 20 * time.Second
	a := newTestAPI(t, cfg, Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, `{}`, &calls))})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent,
		`{"kind":"container","start":"2026-12-08T22:00:00Z","end":"2026-12-09T02:00:00Z","body":{"size":1}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(calls) != 1 || calls[0].body != `{"size":1,"timeout":"20000ms"}` {
		t.Errorf("calls = %+v", calls)
	}
}

func TestLogSearchCapsTheRangeOfAKindWithoutMax(t *testing.T) {
	var calls []searchCall
	cfg := testConfig()
	cfg.Logs.Kinds[LogKindKernel] = LogIndex{Prefix: "dmesg-"}
	a := newTestAPI(t, cfg, Stores{OpenSearch: newOpenSearch(searchStore(t, http.StatusOK, `{}`, &calls))})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent,
		`{"kind":"kernel","start":"0001-01-01T00:00:00Z","end":"2026-12-09T12:00:00Z","body":{}}`)
	body := decode(t, rec)
	if body["start"] != "2026-09-10T12:00:00.000Z" {
		t.Errorf("start = %v, want 90 days before end", body["start"])
	}
	if n := len(body["indices"].([]any)); n != 91 {
		t.Errorf("%d indices, want 91", n)
	}
}

func TestLogSearchAnswersATooLargeResultWith413(t *testing.T) {
	var calls []searchCall
	big := `{"hits":{"hits":[` + strings.Repeat(`{"_source":{"log":"x"}},`, 1000) + `{}]}}`
	os := newOpenSearchLimited(t, searchStore(t, http.StatusOK, big, &calls), 1024)
	a := newTestAPI(t, testConfig(), Stores{OpenSearch: os})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerDebugAgent,
		`{"kind":"container","start":"2026-12-08T22:00:00Z","end":"2026-12-09T02:00:00Z","body":{}}`)
	e := wantError(t, rec, http.StatusRequestEntityTooLarge, CodeResultTooLarge, "opensearch")
	if !strings.Contains(e["message"].(string), "ask for less") {
		t.Errorf("message = %v", e["message"])
	}
}

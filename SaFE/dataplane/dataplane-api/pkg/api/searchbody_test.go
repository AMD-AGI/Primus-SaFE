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

func TestCheckSearchBodyAllowsOnlyTheListedQueryTypes(t *testing.T) {
	for body, want := range map[string]string{
		`{"query":{"terms_set":{"f":{"terms":["a"],"minimum_should_match_script":{"source":"1"}}}}}`:   "scripts are not allowed",
		`{"query":{"terms_set":{"f":{"terms":["a"],"minimum_should_match_field":"n"}}}}`:               "query type terms_set is not allowed",
		`{"query":{"regexp":{"msg":{"value":"(.*a){20}","max_determinized_states":100000000}}}}`:       "the cost bound of a regular expression is not changed",
		`{"query":{"query_string":{"query":"*a*","max_determinized_states":100000000}}}`:               "the cost bound of a regular expression is not changed",
		`{"query":{"wildcard":{"msg":"*error"}}}`:                                                      "a pattern may not start with * or ?",
		`{"query":{"wildcard":{"msg":{"value":"?rror"}}}}`:                                             "a pattern may not start with * or ?",
		`{"query":{"wildcard":{"msg":{"wildcard":"*rror"}}}}`:                                          "a pattern may not start with * or ?",
		`{"query":{"fuzzy":{"msg":"eror"}}}`:                                                           "query type fuzzy is not allowed",
		`{"query":{"bool":{"must":[{"match_all":{}},{"function_score":{"query":{"match_all":{}}}}]}}}`: "body.query.bool.must[1]: query type function_score is not allowed",
		`{"query":{"bool":{"filter":{"span_term":{"f":"x"}}}}}`:                                        "body.query.bool.filter: query type span_term is not allowed",
		`{"query":{"nested":{"path":"p","query":{"simple_query_string":{"query":"*"}}}}}`:              "query type simple_query_string is not allowed",
		`{"query":{"dis_max":{"queries":[{"distance_feature":{}}]}}}`:                                  "query type distance_feature is not allowed",
		`{"query":{"boosting":{"positive":{"match_all":{}},"negative":{"geo_distance":{}}}}}`:          "query type geo_distance is not allowed",
		`{"query":{"constant_score":{"filter":{"intervals":{}}}}}`:                                     "query type intervals is not allowed",
		`{"query":{"bool":1}}`:                                             "body.query.bool must be an object",
		`{"query":{"query_string":"x"}}`:                                   "body.query.query_string must be an object",
		`{"query":{"wildcard":"x"}}`:                                       "body.query.wildcard must be an object",
		`{"query":{"term":{"a":"b"},"match_all":{}}}`:                      "must be an object holding one query",
		`{"query":[]}`:                                                     "must be an object holding one query",
		`{"aggs":{"a":{"filter":{"fuzzy":{"f":"x"}}}}}`:                    "body.aggs.a.filter: query type fuzzy is not allowed",
		`{"aggs":{"a":{"filters":{"filters":{"x":{"fuzzy":{"f":"x"}}}}}}}`: "body.aggs.a.filters.filters.x: query type fuzzy",
		`{"aggs":{"a":{"filters":{"filters":[{"fuzzy":{"f":"x"}}]}}}}`:     "body.aggs.a.filters.filters[0]: query type fuzzy",
		`{"aggs":{"a":{"filters":{"filters":1}}}}`:                         "filters must be an object or a list of queries",
		`{"aggs":{"a":{"filters":1}}}`:                                     "body.aggs.a.filters must be an object",
		`{"from":1,"size":9223372036854775807}`:                            "from + size must be between 0 and 10000",
		`{"from":9223372036854775807,"size":1}`:                            "from + size must be between 0 and 10000",
		// A sort on a nested field holds a query, at every level of nested, and in nested_filter, its older form.
		`{"sort":[{"p.n":{"order":"asc","nested":{"path":"p","filter":{"fuzzy":{"p.a":"x"}}}}}]}`:      "body.sort[0].p.n.nested.filter: query type fuzzy is not allowed",
		`{"sort":{"p.q.n":{"nested":{"path":"p","nested":{"path":"p.q","filter":{"span_term":{}}}}}}}`: "body.sort.p.q.n.nested.nested.filter: query type span_term is not allowed",
		`{"sort":[{"p.n":{"nested_filter":{"fuzzy":{"p.a":"x"}}}}]}`:                                   "body.sort[0].p.n.nested_filter: query type fuzzy is not allowed",
		`{"sort":[{"p.n":{"nested":"p"}}]}`:                                                            "body.sort[0].p.n.nested must be an object",
		// Queries the checks would not see: one encoded in a wrapper, and the sorts and highlights of inner hits.
		`{"query":{"wrapper":{"query":"eyJtYXRjaF9hbGwiOnt9fQ=="}}}`:                                     "body.query: query type wrapper is not allowed",
		`{"sort":[{"p.n":{"nested":{"path":"p","filter":{"wrapper":{"query":"e30="}}}}}]}`:               "body.sort[0].p.n.nested.filter: query type wrapper is not allowed",
		`{"query":{"nested":{"path":"p","query":{"match_all":{}},"inner_hits":{"sort":[{"x":"asc"}]}}}}`: "body.query.nested.inner_hits is not allowed; nested takes query, path",
		// A key of a compound query that is neither a query key nor a parameter: bool's deprecated alias mustNot,
		// which OpenSearch parses as must_not, wherever a query is read, and any other.
		`{"query":{"bool":{"mustNot":[{"fuzzy":{"message":"x"}}]}}}`:                                          "body.query.bool.mustNot is not allowed; bool takes must, should, filter, must_not",
		`{"query":{"bool":{"mustNot":{"span_term":{"message":"x"}}}}}`:                                        "body.query.bool.mustNot is not allowed",
		`{"query":{"bool":{"mustNot":{"wildcard":{"message":"*x"}}}}}`:                                        "body.query.bool.mustNot is not allowed",
		`{"query":{"bool":{"mustNot":{"query_string":{"query":"*x","allow_leading_wildcard":true}}}}}`:        "body.query.bool.mustNot is not allowed",
		`{"aggs":{"a":{"filter":{"bool":{"mustNot":{"fuzzy":{"message":"x"}}}}}}}`:                            "body.aggs.a.filter.bool.mustNot is not allowed",
		`{"sort":[{"p.n":{"nested":{"path":"p","filter":{"bool":{"mustNot":{"fuzzy":{"p.a":"x"}}}}}}}]}`:      "body.sort[0].p.n.nested.filter.bool.mustNot is not allowed",
		`{"query":{"constant_score":{"filter":{"match_all":{}},"query":{"fuzzy":{"message":"x"}}}}}`:          "body.query.constant_score.query is not allowed; constant_score takes filter, boost, _name",
		`{"query":{"dis_max":{"queries":[{"match_all":{}}],"query":{"fuzzy":{"message":"x"}}}}}`:              "body.query.dis_max.query is not allowed",
		`{"query":{"boosting":{"positive":{"match_all":{}},"negative":{"match_all":{}},"positive_boost":2}}}`: "body.query.boosting.positive_boost is not allowed",
	} {
		_, err := checkSearchBody([]byte(body), 0)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", body, err, want)
		}
	}
	deep := `{"query":` + strings.Repeat(`{"bool":{"must":`, 70) + `{"match_all":{}}` + strings.Repeat(`}}`, 70) + `}`
	if err := checkQuery("body.query", mustDecode(t, deep)["query"], 0); err == nil || !strings.Contains(err.Error(), "nests deeper") {
		t.Errorf("70 nested bools: %v", err)
	}
}

func TestCheckSearchBodyAdmitsTheAllowedQueriesAndTurnsOffLeadingWildcards(t *testing.T) {
	body := `{"query":{"bool":{"must":[{"match":{"log":"error"}},{"match_phrase":{"log":"out of memory"}}],
		"should":{"multi_match":{"query":"x","fields":["a","b"]}},"must_not":[{"exists":{"field":"f"}}],
		"filter":[{"range":{"@timestamp":{"gte":"now-1h"}}},{"prefix":{"pod":"train-"}},{"wildcard":{"pod":"train-*"}},
		{"regexp":{"pod":"train-[0-9]+"}},{"ids":{"values":["1"]}},{"query_string":{"query":"error AND gpu"}},
		{"nested":{"path":"p","query":{"term":{"p.a":1}}}},{"constant_score":{"filter":{"match_phrase_prefix":{"log":"cud"}}}},
		{"dis_max":{"queries":[{"match_none":{}}]}},{"boosting":{"positive":{"match_all":{}},"negative":{"term":{"a":1}},"negative_boost":0.5}}]}},
		"aggs":{"errors":{"filter":{"match":{"log":"error"}}},"split":{"filters":{"filters":{"gpu":{"match":{"log":"gpu"}}}}}}}`
	out, err := checkSearchBody([]byte(body), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"query_string":{"allow_leading_wildcard":false,"query":"error AND gpu"}`) {
		t.Errorf("query_string was not given allow_leading_wildcard false: %s", out)
	}
}

// The parameters of each compound query pass, and wrapper and inner_hits, being query types or options only, are
// field names like any other.
func TestCheckSearchBodyAdmitsCompoundParametersAndFieldsNamedLikeQueries(t *testing.T) {
	for _, body := range []string{
		`{"query":{"bool":{"must":{"match_all":{}},"should":[{"term":{"a":1}}],"minimum_should_match":1,"adjust_pure_negative":true,"boost":2,"_name":"b"}}}`,
		`{"query":{"constant_score":{"filter":{"term":{"a":1}},"boost":1.5,"_name":"c"}}}`,
		`{"query":{"dis_max":{"queries":[{"term":{"a":1}}],"tie_breaker":0.3,"boost":1,"_name":"d"}}}`,
		`{"query":{"boosting":{"positive":{"match_all":{}},"negative":{"term":{"a":1}},"negative_boost":0.5,"boost":1,"_name":"e"}}}`,
		`{"query":{"nested":{"path":"p","query":{"term":{"p.a":1}},"score_mode":"max","ignore_unmapped":true,"boost":1,"_name":"n"}}}`,
		`{"query":{"term":{"wrapper":"x"}}}`,
		`{"query":{"match":{"inner_hits":"x"}}}`,
		`{"sort":[{"wrapper":"asc"},{"inner_hits":{"order":"desc"}}]}`,
		`{"aggs":{"w":{"terms":{"field":"wrapper"}}}}`,
	} {
		if _, err := checkSearchBody([]byte(body), 0); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// Sorts on plain and nested fields whose filters are allowed queries pass.
func TestCheckSearchBodyAdmitsSortsWithAllowedNestedFilters(t *testing.T) {
	body := `{"sort":["_score",{"@timestamp":"desc"},{"p.n":{"order":"asc","nested":{"path":"p","filter":{"term":{"p.a":1}},
		"nested":{"path":"p.q","filter":{"range":{"p.q.t":{"gte":1}}}}}}},{"p.m":{"nested_filter":{"match":{"p.a":"x"}}}}]}`
	if _, err := checkSearchBody([]byte(body), 0); err != nil {
		t.Fatal(err)
	}
}

func mustDecode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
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

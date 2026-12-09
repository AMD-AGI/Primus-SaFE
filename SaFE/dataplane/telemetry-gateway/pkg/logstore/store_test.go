/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logstore

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/logs"
)

const testToken = "s3cret"

// fakeOpenSearch records the bulk bodies it gets and answers with a canned
// status and body.
type fakeOpenSearch struct {
	srv *httptest.Server

	mu     sync.Mutex
	bodies []string
	auth   string
	status int
	resp   string
	block  chan struct{}
	seen   chan struct{}
}

func newFake(t *testing.T) *fakeOpenSearch {
	t.Helper()
	f := &fakeOpenSearch{status: http.StatusOK, resp: `{"errors":false,"items":[]}`}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, r.Method+" "+r.URL.Path+"\n"+string(data))
		f.auth = r.Header.Get("Authorization")
		status, resp, block, seen := f.status, f.resp, f.block, f.seen
		f.mu.Unlock()
		if seen != nil {
			seen <- struct{}{}
		}
		if block != nil {
			<-block
		}
		w.WriteHeader(status)
		io.WriteString(w, resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenSearch) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

func newRouter(t *testing.T, opts Options, offer OfferFunc) (*gin.Engine, bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	return r, Register(r, opts, offer)
}

func baseOpts(url string) Options {
	return Options{Enabled: true, URL: url, Token: testToken}
}

func line(id, ts, msg string) string {
	return `{"_id":"` + id + `","doc":{"@timestamp":"` + ts + `","message":"` + msg + `","stream":"stdout",` +
		`"kubernetes":{"pod_name":"p","namespace_name":"ns","pod_id":"uid","host":"vk-1","container_name":"c",` +
		`"labels":{"primus-safe_workload_id":"wl-1","primus-safe_workload_dispatch_count":"2"}}}}` + "\n"
}

func post(r http.Handler, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, Route, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRouteIsOffUnlessEnabledWithTokenAndURL(t *testing.T) {
	cases := map[string]Options{
		"disabled": {URL: "http://os:9200", Token: testToken},
		"no token": {Enabled: true, URL: "http://os:9200"},
		"no url":   {Enabled: true, Token: testToken},
		"zero":     {},
	}
	for name, opts := range cases {
		r, on := newRouter(t, opts, nil)
		if on {
			t.Errorf("%s: Register reported the route on", name)
		}
		if w := post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken); w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, w.Code)
		}
	}
	if _, on := newRouter(t, baseOpts("http://os:9200"), nil); !on {
		t.Error("route is off with enabled, token and url set")
	}
}

// A self-signed OpenSearch certificate is refused as unreachable unless the
// store is told to skip verification.
func TestSelfSignedOpenSearchNeedsInsecureSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"errors":false,"items":[]}`)
	}))
	t.Cleanup(srv.Close)
	body := line("a", "2026-01-02T03:04:05Z", "hi")

	r, _ := newRouter(t, baseOpts(srv.URL), nil)
	if w := post(r, body, testToken); w.Code != http.StatusServiceUnavailable {
		t.Errorf("verifying: status = %d, want 503", w.Code)
	}

	opts := baseOpts(srv.URL)
	opts.InsecureSkipVerify = true
	r, _ = newRouter(t, opts, nil)
	if w := post(r, body, testToken); w.Code != http.StatusOK {
		t.Errorf("skipping verification: status = %d %q, want 200", w.Code, w.Body.String())
	}
}

func TestBadTokenIs401(t *testing.T) {
	f := newFake(t)
	r, _ := newRouter(t, baseOpts(f.srv.URL), nil)
	body := line("a", "2026-01-02T03:04:05Z", "hi")
	for name, token := range map[string]string{"missing": "", "wrong": "nope", "prefix": testToken[:3]} {
		if w := post(r, body, token); w.Code != http.StatusUnauthorized {
			t.Errorf("%s token: status = %d, want 401", name, w.Code)
		}
	}
	if len(f.requests()) != 0 {
		t.Error("opensearch got a request for unauthorized calls")
	}
}

func TestSuccessWritesBulkWithIndexAndID(t *testing.T) {
	f := newFake(t)
	opts := baseOpts(f.srv.URL)
	opts.Username, opts.Password = "u", "p"
	r, _ := newRouter(t, opts, nil)

	// The second line is 23:30 at -05:00, which is the next UTC day.
	body := line("id-1", "2026-01-02T03:04:05Z", "one") + "\n" + line("id-2", "2026-01-02T23:30:00-05:00", "two")
	w := post(r, body, testToken)
	if w.Code != http.StatusOK || w.Body.String() != `{"indexed":2}` {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}

	reqs := f.requests()
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "POST /_bulk\n") || !strings.HasPrefix(f.auth, "Basic ") {
		t.Fatalf("requests = %q, auth = %q, want one basic-auth POST /_bulk", reqs, f.auth)
	}
	lines := strings.Split(strings.TrimSuffix(reqs[0], "\n"), "\n")[1:]
	if len(lines) != 4 {
		t.Fatalf("bulk has %d lines, want 4: %q", len(lines), reqs[0])
	}
	wantAct := []string{
		`{"index":{"_index":"node-2026.01.02","_id":"id-1"}}`,
		`{"index":{"_index":"node-2026.01.03","_id":"id-2"}}`,
	}
	for i, want := range wantAct {
		if lines[2*i] != want {
			t.Errorf("action %d = %s, want %s", i, lines[2*i], want)
		}
	}
	if !strings.Contains(lines[1], `"message":"one"`) || !strings.Contains(lines[1], `"primus-safe_workload_dispatch_count":"2"`) {
		t.Errorf("doc was not written as sent: %s", lines[1])
	}
}

func TestBulkFailuresMapToStatus(t *testing.T) {
	cases := []struct {
		name       string
		httpStatus int
		resp       string
		want       int
		wantBody   string
	}{
		{"item 429", 200, `{"errors":true,"items":[{"index":{"status":200}},{"index":{"status":429,"error":{"type":"es_rejected_execution_exception","reason":"queue full"}}}]}`, 503, "429"},
		{"retryable wins over earlier hard error", 200, `{"errors":true,"items":[{"index":{"status":400,"error":{"type":"x","reason":"y"}}},{"index":{"status":429}}]}`, 503, "429"},
		{"item 400", 200, `{"errors":true,"items":[{"index":{"status":200}},{"index":{"status":400,"error":{"type":"mapper_parsing_exception","reason":"bad field"}}},{"index":{"status":409,"error":{"type":"later","reason":"later"}}}]}`, 422, "mapper_parsing_exception: bad field"},
		{"http 500", 500, `oops`, 503, "500"},
		{"http 401", 401, `denied`, 502, "401"},
		{"unreadable answer", 200, `not json`, 502, "parse bulk response"},
	}
	for _, tc := range cases {
		f := newFake(t)
		f.status, f.resp = tc.httpStatus, tc.resp
		r, _ := newRouter(t, baseOpts(f.srv.URL), nil)
		w := post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken)
		if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.wantBody) {
			t.Errorf("%s: status %d body %q, want %d with %q", tc.name, w.Code, w.Body.String(), tc.want, tc.wantBody)
		}
		if tc.want == 503 && w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: 503 without Retry-After", tc.name)
		}
	}
}

func TestUnreachableAndSlowOpenSearchAre503(t *testing.T) {
	f := newFake(t)
	url := f.srv.URL
	f.srv.Close()
	r, _ := newRouter(t, baseOpts(url), nil)
	if w := post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unreachable: status = %d, want 503", w.Code)
	}

	slow := newFake(t)
	slow.block = make(chan struct{})
	t.Cleanup(func() { close(slow.block) })
	opts := baseOpts(slow.srv.URL)
	opts.BulkTimeout = 50 * time.Millisecond
	r, _ = newRouter(t, opts, nil)
	if w := post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken); w.Code != http.StatusServiceUnavailable {
		t.Errorf("timeout: status = %d, want 503", w.Code)
	}
}

func TestSaturatedStoreAnswers429WithRetryAfter(t *testing.T) {
	f := newFake(t)
	f.block, f.seen = make(chan struct{}), make(chan struct{}, 1)
	opts := baseOpts(f.srv.URL)
	opts.MaxInFlight = 1
	r, _ := newRouter(t, opts, nil)

	done := make(chan int, 1)
	go func() { done <- post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken).Code }()
	<-f.seen // the first bulk is in flight and holds the only slot

	w := post(r, line("b", "2026-01-02T03:04:05Z", "hi"), testToken)
	if w.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" || len(f.requests()) != 1 {
		t.Error("429 without Retry-After, or a second bulk reached opensearch")
	}

	close(f.block)
	if code := <-done; code != http.StatusOK {
		t.Errorf("first request status = %d, want 200", code)
	}
}

func TestBadLineRejectsTheWholeRequest(t *testing.T) {
	good := line("a", "2026-01-02T03:04:05Z", "hi")
	cases := []struct {
		name, body, want string
	}{
		{"not json", good + "{oops\n", "line 2"},
		{"no id", good + `{"doc":{}}` + "\n", "line 2"},
		{"bad timestamp", good + line("b", "yesterday", "hi"), "line 2"},
		{"no message", good + line("b", "2026-01-02T03:04:05Z", ""), "line 2"},
		{"no workload id", "\n" + `{"_id":"b","doc":{"@timestamp":"2026-01-02T03:04:05Z","message":"m","kubernetes":{"labels":{}}}}` + "\n", "line 2"},
		{"empty", "\n\n", "no documents"},
	}
	for _, tc := range cases {
		f := newFake(t)
		r, _ := newRouter(t, baseOpts(f.srv.URL), nil)
		w := post(r, tc.body, testToken)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) || len(f.requests()) != 0 {
			t.Errorf("%s: status %d body %q bulks %d, want 400 with %q and no bulk", tc.name, w.Code, w.Body.String(), len(f.requests()), tc.want)
		}
	}
}

func TestOversizeBodyIs413(t *testing.T) {
	f := newFake(t)
	opts := baseOpts(f.srv.URL)
	opts.MaxBodyBytes = 256
	r, _ := newRouter(t, opts, nil)
	w := post(r, line("a", "2026-01-02T03:04:05Z", strings.Repeat("x", 512)), testToken)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

func TestOfferRunsOnlyAfterSuccess(t *testing.T) {
	var offered []logs.LogEntry
	offer := func(entries []logs.LogEntry) bool {
		offered = append(offered, entries...)
		return true
	}

	f := newFake(t)
	f.status, f.resp = 200, `{"errors":true,"items":[{"index":{"status":429}}]}`
	r, _ := newRouter(t, baseOpts(f.srv.URL), offer)
	post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken)
	if len(offered) != 0 {
		t.Fatalf("offered %d entries after a failed bulk", len(offered))
	}
	f.mu.Lock()
	f.resp = `{"errors":false}`
	f.mu.Unlock()
	if w := post(r, line("a", "2026-01-02T03:04:05Z", "hi"), testToken); w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if len(offered) != 1 || offered[0].Message != "hi" || offered[0].Kubernetes == nil ||
		offered[0].Kubernetes.PodName != "p" || offered[0].Kubernetes.Host != "vk-1" {
		t.Errorf("offered = %+v", offered)
	}
}

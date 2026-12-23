// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	mcpserver "github.com/AMD-AIG-AIMA/SAFE/common/pkg/mcp/server"
)

func TestAPICall_MissingHTTPRequest(t *testing.T) {
	t.Parallel()
	_, err := APICall(context.Background(), http.MethodGet, "/clusters", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "incoming HTTP request") {
		t.Fatalf("error %q should mention incoming HTTP request", err.Error())
	}
}

func TestAPICall_SuccessfulGET(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method: got %q want GET", r.Method)
		}
		wantPath := "/" + common.PrimusRouterCustomRootPath + "/clusters"
		if r.URL.Path != wantPath {
			t.Errorf("path: got %q want %q", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[1,2],"ok":true}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	got, err := APICall(ctx, http.MethodGet, "/clusters", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"items": []any{float64(1), float64(2)},
		"ok":    true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestAPICall_SuccessfulPOSTWithBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method: got %q want POST", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != common.JsonContentType {
			t.Errorf("Content-Type: got %q want %q", ct, common.JsonContentType)
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Fatalf("body json: %v", err)
		}
		if body["hello"] != "world" {
			t.Fatalf("body: %#v", body)
		}
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	got, err := APICall(ctx, http.MethodPost, "/clusters", map[string]any{"hello": "world"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]any{"created": true}) {
		t.Fatalf("got %#v", got)
	}
}

func TestAPICall_ForwardsAuthorization(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("Authorization"), "Bearer secret-token"; got != want {
			t.Errorf("Authorization: got %q want %q", got, want)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	req.Header.Set("Authorization", "Bearer secret-token")
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	if _, err := APICall(ctx, http.MethodGet, "/x", nil); err != nil {
		t.Fatal(err)
	}
}

func TestAPICall_Non2xx(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	_, err := APICall(ctx, http.MethodGet, "/clusters", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Fatalf("error should contain status: %v", err)
	}
}

// TestAPICall_ErrorBodySanitised verifies that raw REST error bodies are
// NOT echoed back to MCP/LLM callers. Only the HTTP status, the apiserver's
// errorCode and, for a client error, its errorMessage reach the caller; the
// other fields of the body, and a server error's message (which can be the raw
// Go error of an internal failure: a database or network error with its
// addresses), must stay in server logs.
func TestAPICall_ErrorBodySanitised(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"errorCode":"Primus.00001","errorMessage":"sql: SELECT * FROM users WHERE token='abcd'","references":["secret-7"],"store":"pg-10.1.2.3"}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	_, err := APICall(ctx, http.MethodGet, "/secret", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if msg != "api GET /secret: 500 Internal Server Error (Primus.00001)" {
		t.Fatalf("a server error should expose status + errorCode only, got: %v", err)
	}
	for _, leaked := range []string{"SELECT", "abcd", "errorMessage", "secret-7", "pg-10.1.2.3", "references"} {
		if strings.Contains(msg, leaked) {
			t.Fatalf("raw body must NOT leak to caller (%q), got: %v", leaked, err)
		}
	}
}

// TestAPICall_ClientErrorPassesTheReasonThrough verifies that a refused request
// (4xx) whose body gives a reason tells the caller why: the apiserver's
// errorMessage follows the status and errorCode, so an assistant can say what
// was refused and why instead of a bare 403. Nothing else of the body goes with
// it, and a body that gives none leaves the status and the code as they were.
func TestAPICall_ClientErrorPassesTheReasonThrough(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", errorMessageMax+50)
	tests := []struct {
		name string
		code int
		body string
		want string
	}{
		{
			name: "403 with code and reason",
			code: http.StatusForbidden,
			body: `{"errorCode":"Primus.00007","errorMessage":"the user has no permission to create workload in workspace ws1"}`,
			want: "api GET /x: 403 Forbidden (Primus.00007): the user has no permission to create workload in workspace ws1",
		},
		{
			name: "a 404 is a client error too",
			code: http.StatusNotFound,
			body: `{"errorCode":"Primus.00005","errorMessage":"workload w1 not found"}`,
			want: "api GET /x: 404 Not Found (Primus.00005): workload w1 not found",
		},
		{
			name: "a reason with no code",
			code: http.StatusBadRequest,
			body: `{"errorMessage":"the priority must be 0, 1 or 2"}`,
			want: "api GET /x: 400 Bad Request: the priority must be 0, 1 or 2",
		},
		{
			name: "the reason is one line: white space and control characters become one space",
			code: http.StatusConflict,
			body: `{"errorCode":"Primus.00009","errorMessage":"  the workspace\n\tis   in use\r\n\u0000by 2 workloads  "}`,
			want: "api GET /x: 409 Conflict (Primus.00009): the workspace is in use by 2 workloads",
		},
		{
			name: "a long reason is cut and the cut is marked",
			code: http.StatusForbidden,
			body: `{"errorCode":"Primus.00007","errorMessage":"` + long + `"}`,
			want: "api GET /x: 403 Forbidden (Primus.00007): " + long[:errorMessageMax-1] + "…",
		},
		{
			name: "bytes that are not UTF-8 are read as the replacement character",
			code: http.StatusBadRequest,
			body: "{\"errorMessage\":\"the name \xff\xfe is not valid\"}",
			want: "api GET /x: 400 Bad Request: the name \uFFFD\uFFFD is not valid",
		},
		{
			name: "bytes that are not UTF-8 at the cut are one character each, and the cut falls between characters",
			code: http.StatusBadRequest,
			body: "{\"errorMessage\":\"" + strings.Repeat("x", errorMessageMax-2) + "\xffyz\"}",
			want: "api GET /x: 400 Bad Request: " + strings.Repeat("x", errorMessageMax-2) + "\uFFFD…",
		},
		{
			name: "a reason of exactly the limit is not cut",
			code: http.StatusForbidden,
			body: `{"errorMessage":"` + strings.Repeat("b", errorMessageMax) + `"}`,
			want: "api GET /x: 403 Forbidden: " + strings.Repeat("b", errorMessageMax),
		},
		{
			name: "one character over the limit is cut, to the limit in all",
			code: http.StatusForbidden,
			body: `{"errorMessage":"` + strings.Repeat("b", errorMessageMax+1) + `"}`,
			want: "api GET /x: 403 Forbidden: " + strings.Repeat("b", errorMessageMax-1) + "…",
		},
		{
			name: "white space after the limit is no reason to cut",
			code: http.StatusForbidden,
			body: `{"errorMessage":"` + strings.Repeat("b", errorMessageMax) + `   \n  "}`,
			want: "api GET /x: 403 Forbidden: " + strings.Repeat("b", errorMessageMax),
		},
		{
			name: "a body over the probe cap yields no code and no message: the status alone",
			code: http.StatusForbidden,
			body: `{"errorCode":"Primus.00007","errorMessage":"` + strings.Repeat("c ", errorProbeMax) + `"}`,
			want: "api GET /x: 403 Forbidden",
		},
		{
			name: "a multi-byte reason is cut at a character, not in the middle of one",
			code: http.StatusForbidden,
			body: `{"errorMessage":"` + strings.Repeat("权", errorMessageMax+1) + `"}`,
			want: "api GET /x: 403 Forbidden: " + strings.Repeat("权", errorMessageMax-1) + "…",
		},
		{
			name: "no reason: as before",
			code: http.StatusForbidden,
			body: `{"errorCode":"Primus.00007","errorMessage":"   "}`,
			want: "api GET /x: 403 Forbidden (Primus.00007)",
		},
		{
			name: "the other fields of the body do not go with the code and the reason",
			code: http.StatusConflict,
			body: `{"errorCode":"Primus.00009","errorMessage":"in use","references":["secret-7"],"store":"pg","retryAfter":3,"extra":{"token":"abcd"}}`,
			want: "api GET /x: 409 Conflict (Primus.00009): in use",
		},
		{
			name: "a body that is not JSON is not echoed",
			code: http.StatusForbidden,
			body: `<html>denied: token=abcd</html>`,
			want: "api GET /x: 403 Forbidden",
		},
		{
			name: "a message that is not a string is not echoed, and the code beside it is still read",
			code: http.StatusForbidden,
			body: `{"errorCode":"Primus.00007","errorMessage":{"token":"abcd"}}`,
			want: "api GET /x: 403 Forbidden (Primus.00007)",
		},
		{
			name: "a code that is not a string is not echoed, and the reason beside it is still read",
			code: http.StatusForbidden,
			body: `{"errorCode":7,"errorMessage":"the workspace is closed"}`,
			want: "api GET /x: 403 Forbidden: the workspace is closed",
		},
		{
			name: "a JSON value that is not an object is not echoed",
			code: http.StatusForbidden,
			body: `["errorMessage","abcd"]`,
			want: "api GET /x: 403 Forbidden",
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			ctx := mcpserver.ContextWithHTTPRequest(context.Background(), newFakeReq(t, srv.URL))
			_, err := APICall(ctx, http.MethodGet, "/x", nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Error() != tc.want {
				t.Fatalf("error = %q, want %q", err.Error(), tc.want)
			}
		})
	}
}

// TestAPICall_ServerErrorKeepsItsMessageOut verifies that only a refusal (4xx)
// passes the apiserver's message on. A 5xx's can be the raw Go error of an
// internal failure (the apiserver turns an error it does not know into a 500
// that carries its text), which is not told apart from a fixed message, so none
// is passed on; and a 3xx that gets this far (a 300 with no Location; Go's
// client follows a 301, 302, 303, 307 or 308 that has one) is no refusal, so it
// has no reason to pass on.
func TestAPICall_ServerErrorKeepsItsMessageOut(t *testing.T) {
	t.Parallel()
	for _, code := range []int{
		http.StatusMultipleChoices, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable,
	} {
		code := code
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"errorCode":"Primus.00001","errorMessage":"dial tcp 10.1.2.3:5432: connection refused"}`))
			}))
			defer srv.Close()

			ctx := mcpserver.ContextWithHTTPRequest(context.Background(), newFakeReq(t, srv.URL))
			_, err := APICall(ctx, http.MethodGet, "/x", nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), "10.1.2.3") || strings.Contains(err.Error(), "refused") {
				t.Fatalf("a server error's message must stay in the log, got: %v", err)
			}
			if !strings.Contains(err.Error(), "Primus.00001") {
				t.Fatalf("the errorCode still goes with it, got: %v", err)
			}
		})
	}
}

// TestAPICall_HonoursClientTimeout verifies that the package-level client
// has a finite timeout, so a hung downstream handler doesn't leak goroutines
// behind departed LLM clients.
//
// Intentionally NOT t.Parallel: this test mutates the package-level
// APICallClient and restores it on exit, which would race other parallel
// APICall tests that share the same global.
func TestAPICall_HonoursClientTimeout(t *testing.T) {
	origClient := APICallClient
	APICallClient = &http.Client{Timeout: 50 * time.Millisecond}
	defer func() { APICallClient = origClient }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sleep longer than the client timeout so the call must abort.
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	start := time.Now()
	_, err := APICall(ctx, http.MethodGet, "/slow", nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("call should fail fast around 50ms, took %v", elapsed)
	}
}

// TestAPICall_HonoursContextCancel verifies APICall respects the caller's
// ctx, so a client disconnect aborts the in-flight downstream call.
func TestAPICall_HonoursContextCancel(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wait for either the request ctx to die or 5s to pass.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx, cancel := context.WithCancel(mcpserver.ContextWithHTTPRequest(context.Background(), req))
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := APICall(ctx, http.MethodGet, "/hang", nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error from cancelled ctx")
	}
	if elapsed > 1*time.Second {
		t.Fatalf("call should abort with ctx around 30ms, took %v", elapsed)
	}
}

// TestAPICall_DropsIdentityHeaders verifies that client-controlled identity
// headers (UserId/UserName) are NOT forwarded to the downstream REST API,
// preventing identity spoofing when token validation is optional.
func TestAPICall_DropsIdentityHeaders(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get(common.UserId); v != "" {
			t.Errorf("%s should NOT be forwarded, got %q", common.UserId, v)
		}
		if v := r.Header.Get(common.UserName); v != "" {
			t.Errorf("%s should NOT be forwarded, got %q", common.UserName, v)
		}
		if v := r.Header.Get("Authorization"); v != "Bearer ok" {
			t.Errorf("Authorization should be forwarded, got %q", v)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	req.Header.Set("Authorization", "Bearer ok")
	req.Header.Set(common.UserId, "attacker-uid")
	req.Header.Set(common.UserName, "root")
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	if _, err := APICall(ctx, http.MethodGet, "/x", nil); err != nil {
		t.Fatal(err)
	}
}

func TestAPICall_Empty2xxBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	got, err := APICall(ctx, http.MethodGet, "/clusters", nil)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := got.(map[string]any)
	if !ok || m == nil {
		t.Fatalf("want non-nil map[string]any, got %#v", got)
	}
	if len(m) != 0 {
		t.Fatalf("want empty map, got %#v", m)
	}
}

func TestAPICall_XForwardedProtoUsesHTTPSURL(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("server should not receive plain request when client speaks TLS to wrong endpoint")
	}))
	defer srv.Close()

	req := newFakeReq(t, srv.URL)
	req.Header.Set("X-Forwarded-Proto", "https")
	ctx := mcpserver.ContextWithHTTPRequest(context.Background(), req)
	_, err := APICall(ctx, http.MethodGet, "/clusters", nil)
	if err == nil {
		t.Fatal("expected error connecting with https URL to plain HTTP server")
	}
	if !strings.Contains(err.Error(), "https://") {
		t.Fatalf("error should mention https URL for debugging: %v", err)
	}
}

func TestGetStr(t *testing.T) {
	t.Parallel()
	if got := getStr(nil, "k"); got != "" {
		t.Fatalf("nil map: got %q", got)
	}
	m := map[string]any{"a": "x", "b": nil, "c": 42, "d": true}
	if getStr(m, "missing") != "" {
		t.Fatal()
	}
	if getStr(m, "b") != "" {
		t.Fatal()
	}
	if getStr(m, "a") != "x" {
		t.Fatal()
	}
	if getStr(m, "c") != "42" {
		t.Fatalf("got %q", getStr(m, "c"))
	}
}

func TestGetInt(t *testing.T) {
	t.Parallel()
	if _, ok := getInt(nil, "k"); ok {
		t.Fatal()
	}
	m := map[string]any{
		"f":     float64(3),
		"i":     7,
		"i64":   int64(9),
		"jn":    json.Number("11"),
		"jnBad": json.Number("abc"),
		"jnF":   json.Number("2.5"),
		"str":   "42",
		"bad":   "x",
		"nil":   nil,
	}
	testOk := func(key string, want int) {
		t.Helper()
		got, ok := getInt(m, key)
		if !ok || got != want {
			t.Fatalf("%s: got (%d,%v) want (%d,true)", key, got, ok, want)
		}
	}
	testOk("f", 3)
	testOk("i", 7)
	testOk("i64", 9)
	testOk("jn", 11)
	testOk("str", 42)
	if _, ok := getInt(m, "jnBad"); ok {
		t.Fatal("jnBad should fail Int64")
	}
	if _, ok := getInt(m, "jnF"); ok {
		t.Fatal("jnF should not be valid int")
	}
	if _, ok := getInt(m, "bad"); ok {
		t.Fatal()
	}
	if _, ok := getInt(m, "nil"); ok {
		t.Fatal()
	}
	if _, ok := getInt(m, "missing"); ok {
		t.Fatal()
	}
}

func TestGetBool(t *testing.T) {
	t.Parallel()
	if _, ok := getBool(nil, "k"); ok {
		t.Fatal()
	}
	m := map[string]any{"t": true, "f": false, "s": "x", "nil": nil}
	if b, ok := getBool(m, "t"); !ok || !b {
		t.Fatal()
	}
	if b, ok := getBool(m, "f"); !ok || b {
		t.Fatal()
	}
	if _, ok := getBool(m, "s"); ok {
		t.Fatal()
	}
	if _, ok := getBool(m, "nil"); ok {
		t.Fatal()
	}
}

func TestGetFloat(t *testing.T) {
	t.Parallel()
	if _, ok := getFloat(nil, "k"); ok {
		t.Fatal()
	}
	m := map[string]any{
		"f":     float64(1.5),
		"i":     2,
		"i64":   int64(3),
		"jn":    json.Number("4.25"),
		"jnBad": json.Number("abc"),
		"bad":   "x",
		"nil":   nil,
	}
	testOk := func(key string, want float64) {
		t.Helper()
		got, ok := getFloat(m, key)
		if !ok || got != want {
			t.Fatalf("%s: got (%v,%v) want (%v,true)", key, got, ok, want)
		}
	}
	testOk("f", 1.5)
	testOk("i", 2)
	testOk("i64", 3)
	testOk("jn", 4.25)
	if _, ok := getFloat(m, "jnBad"); ok {
		t.Fatal()
	}
	if _, ok := getFloat(m, "bad"); ok {
		t.Fatal()
	}
	if _, ok := getFloat(m, "nil"); ok {
		t.Fatal()
	}
}

func TestBuildQuery(t *testing.T) {
	t.Parallel()
	if got := buildQuery(nil, "a"); got != "" {
		t.Fatalf("nil map: %q", got)
	}
	p := map[string]any{
		"a": nil,
		"b": "v2",
		"c": true,
		"d": float64(3),
		"e": 4,
		"f": int64(5),
		"g": json.Number("6"),
		"h": "only-this",
	}
	// keys b,c,d,e,f,g,h — a skipped (nil). Encode sorts: b,c,d,e,f,g,h
	want := "?" + url.Values{
		"b": {"v2"},
		"c": {"true"},
		"d": {"3"},
		"e": {"4"},
		"f": {"5"},
		"g": {"6"},
		"h": {"only-this"},
	}.Encode()
	if got := buildQuery(p, "a", "h", "g", "f", "e", "d", "c", "b"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if buildQuery(p) != "" {
		t.Fatal()
	}
}

func TestScalarToQueryAndSetQuery(t *testing.T) {
	t.Parallel()
	q := url.Values{}
	setQuery(q, nil, "x", "apiX")
	if len(q) != 0 {
		t.Fatal()
	}
	p := map[string]any{"src": "v", "omit": nil}
	setQuery(q, p, "missing", "api")
	setQuery(q, p, "omit", "api")
	setQuery(q, p, "src", "apiKey")
	if q.Get("apiKey") != "v" || len(q) != 1 {
		t.Fatalf("q: %v", q)
	}
	if s, ok := scalarToQuery("x"); !ok || s != "x" {
		t.Fatal()
	}
}

func TestParseParams(t *testing.T) {
	t.Parallel()
	m, err := parseParams(nil)
	if err != nil || m == nil || len(m) != 0 {
		t.Fatalf("nil raw: %#v %v", m, err)
	}
	m, err = parseParams(json.RawMessage(""))
	if err != nil || m == nil || len(m) != 0 {
		t.Fatalf("empty raw: %#v %v", m, err)
	}
	m, err = parseParams(json.RawMessage(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := m["a"].(float64); !ok || a != 1 {
		t.Fatalf("%#v", m)
	}
	if _, err := parseParams(json.RawMessage(`not json`)); err == nil {
		t.Fatal()
	}
	m, err = parseParams(json.RawMessage(`null`))
	if err != nil || m == nil || len(m) != 0 {
		t.Fatalf("null: %#v %v", m, err)
	}
}

func newFakeReq(t *testing.T, serverURL string) *http.Request {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp/rpc", nil)
	req.Host = u.Host
	return req
}

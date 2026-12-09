/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCallerIsRequired(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, caller := range []string{"", "someone-else", "Grafana"} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", caller, "")
		wantError(t, rec, http.StatusBadRequest, CodeInvalidCaller, "")
	}
	for caller := range knownCallers {
		if rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", caller, ""); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", caller, rec.Code)
		}
	}
}

func TestOutsideThePrefixNeedsNoCaller(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		if rec := send(t, a, http.MethodGet, path, "", ""); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200; body %s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestRateLimitPerCaller(t *testing.T) {
	cfg := testConfig()
	cfg.RateLimits = RateLimits{Default: RateLimit{RPS: 20, Burst: 3}, Callers: map[string]RateLimit{CallerDebugAgent: {RPS: 5, Burst: 2}}}
	a := newTestAPI(t, cfg, Stores{})

	// The clock stands still, so a bucket holds exactly its burst.
	for i := 0; i < 2; i++ {
		if rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, ""); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, rec.Code)
		}
	}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerDebugAgent, "")
	wantError(t, rec, http.StatusTooManyRequests, CodeRateLimited, "")
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1 (a token every 200ms)", got)
	}

	// Another caller has its own bucket, of the default size.
	for i := 0; i < 3; i++ {
		if rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerGrafana, ""); rec.Code != http.StatusOK {
			t.Fatalf("grafana request %d: status = %d", i, rec.Code)
		}
	}
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerGrafana, ""), http.StatusTooManyRequests, CodeRateLimited, "")
}

func TestRetryAfterRoundsUp(t *testing.T) {
	l := newLimiter(RateLimits{Default: RateLimit{RPS: 0.25, Burst: 1}})
	if ok, _ := l.allow("c", testNow); !ok {
		t.Fatal("the first request was refused")
	}
	ok, wait := l.allow("c", testNow)
	if ok || wait != 4*time.Second {
		t.Errorf("allow = %v, %v; want refused for 4s", ok, wait)
	}
	// A refused request takes no token: the next one is due 4s after the first.
	if ok, _ := l.allow("c", testNow.Add(4*time.Second)); !ok {
		t.Error("the request after the wait was refused")
	}
}

func TestUnknownRoutesAreNotFoundWithoutRedirect(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/dataplane/v1/nope"},
		{http.MethodGet, "/dataplane/v1/workloads/"},
		{http.MethodGet, "/dataplane/v1//workloads"},
		{http.MethodGet, "/dataplane/v1/x/../workloads"},
		{http.MethodDelete, "/dataplane/v1/workloads"},
		{http.MethodPost, "/dataplane/v1/workloads"},
		{http.MethodGet, "/dataplane/v1/logs/search"},
		{http.MethodGet, "/dataplane/v2/workloads"},
	} {
		rec := send(t, a, tc.method, tc.path, CallerDebugAgent, "")
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s %s redirected to %s", tc.method, tc.path, loc)
		}
		wantError(t, rec, http.StatusNotFound, CodeNotFound, "")
	}
}

func TestEveryResponseCarriesServerTime(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerGrafana, "")
	if got := decode(t, rec)["server_time"]; got != testServerTime {
		t.Errorf("server_time = %v, want %s", got, testServerTime)
	}
	if got := rec.Header().Get(ServerTimeHeader); got != testServerTime {
		t.Errorf("%s = %q, want %s", ServerTimeHeader, got, testServerTime)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestErrorBodyShape(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	rec := send(t, a, http.MethodPost, "/dataplane/v1/workloads/gpu-utilization/window", CallerSaFEJobManager,
		`{"workload_uids":["a"],"window":"30m","step":"1m"}`)
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"error":       map[string]any{"code": CodeStoreUnavailable, "message": "victoriametrics: not configured", "store": "victoriametrics"},
		"server_time": testServerTime,
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestMetricsAreLabelledByCallerRouteAndStatus(t *testing.T) {
	reg := prometheus.NewRegistry()
	a := New(testConfig(), Stores{}, Options{Now: func() time.Time { return testNow }, Registry: reg})
	send(t, a, http.MethodGet, "/dataplane/v1/workloads/some-uid", CallerDebugAgent, "")
	send(t, a, http.MethodGet, "/dataplane/v1/retention", "", "")
	send(t, a, http.MethodGet, "/dataplane/v1/nope", "made-up", "")

	want := `
# HELP dataplane_api_requests_total Requests answered, by caller, route template and status code.
# TYPE dataplane_api_requests_total counter
dataplane_api_requests_total{caller="debug-agent",route="/dataplane/v1/workloads/{uid}",status="503"} 1
dataplane_api_requests_total{caller="invalid",route="/dataplane/v1/retention",status="400"} 1
dataplane_api_requests_total{caller="invalid",route="unmatched",status="404"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "dataplane_api_requests_total"); err != nil {
		t.Error(err)
	}
	if got := testutil.ToFloat64(a.metrics.storeErrors.WithLabelValues("postgres", CodeStoreUnavailable)); got != 1 {
		t.Errorf("store errors = %v, want 1", got)
	}
}

func TestReadyReportsStoresAndFailsOnlyOnRequiredOnes(t *testing.T) {
	vm := fakeStore(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	})
	stores := Stores{VM: newVM(vm)}

	rec := send(t, newTestAPI(t, testConfig(), stores), http.MethodGet, "/readyz", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", rec.Code, rec.Body.String())
	}
	got := decode(t, rec)["stores"].(map[string]any)
	if got["victoriametrics"] != "ok" || !strings.HasPrefix(got["postgres"].(string), "unavailable") {
		t.Errorf("stores = %v", got)
	}

	cfg := testConfig()
	cfg.RequiredStores = []string{"victoriametrics", "opensearch"}
	if rec := send(t, newTestAPI(t, cfg, stores), http.MethodGet, "/readyz", "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d with opensearch required and absent, want 503", rec.Code)
	}
}

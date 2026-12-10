/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCallerIsOptional(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	callers := []string{"", "someone-else", "Grafana"}
	for caller := range knownCallers {
		callers = append(callers, caller)
	}
	for _, caller := range callers {
		if rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", caller, ""); rec.Code != http.StatusOK {
			t.Errorf("caller %q: status = %d, want 200; body %s", caller, rec.Code, rec.Body.String())
		}
	}
}

// blockingStores is a VictoriaMetrics that holds every request until release is closed, and
// reports on arrived each one it holds.
func blockingStores(t *testing.T) (stores Stores, arrived <-chan struct{}, release func()) {
	t.Helper()
	in := make(chan struct{}, 16)
	done := make(chan struct{})
	vm := fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		in <- struct{}{}
		select {
		case <-done:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	})
	var once sync.Once
	release = func() { once.Do(func() { close(done) }) }
	t.Cleanup(release)
	return Stores{VM: newVM(vm)}, in, release
}

func TestConcurrencyLimit(t *testing.T) {
	stores, arrived, release := blockingStores(t)
	cfg := testConfig()
	cfg.MaxInFlight = 2
	a := newTestAPI(t, cfg, stores)

	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- send(t, a, http.MethodGet, "/dataplane/v1/prometheus/api/v1/query?query=up", CallerGrafana, "").Code
		}()
	}
	for range 2 {
		<-arrived
	}
	if got := testutil.ToFloat64(a.metrics.inFlight); got != 2 {
		t.Errorf("in flight = %v, want 2", got)
	}

	// Whoever the caller, a third request is refused, and outside the prefix nothing is.
	for _, caller := range []string{CallerSaFEAPIServer, ""} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", caller, "")
		wantError(t, rec, http.StatusTooManyRequests, CodeOverloaded, "")
		if got := rec.Header().Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want 1", got)
		}
	}
	for _, path := range []string{"/healthz", "/metrics"} {
		if rec := send(t, a, http.MethodGet, path, "", ""); rec.Code != http.StatusOK {
			t.Errorf("%s while full: status = %d, want 200", path, rec.Code)
		}
	}

	release()
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Errorf("an admitted request got %d", code)
		}
	}
	if got := testutil.ToFloat64(a.metrics.inFlight); got != 0 {
		t.Errorf("in flight after = %v, want 0", got)
	}
	if rec := send(t, a, http.MethodGet, "/dataplane/v1/retention", "", ""); rec.Code != http.StatusOK {
		t.Errorf("after the requests ended: status = %d, want 200", rec.Code)
	}
}

func TestOutsideThePrefixIsNotLimited(t *testing.T) {
	cfg := testConfig()
	cfg.MaxInFlight = 1
	a := newTestAPI(t, cfg, Stores{})
	a.inFlight <- struct{}{}
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		if rec := send(t, a, http.MethodGet, path, "", ""); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200; body %s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestMaxInFlightDefault(t *testing.T) {
	if got := cap(newTestAPI(t, testConfig(), Stores{}).inFlight); got != DefaultMaxInFlight {
		t.Errorf("max in flight = %d, want %d", got, DefaultMaxInFlight)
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
	rec := send(t, a, http.MethodPost, "/dataplane/v1/logs/search", CallerSaFEAPIServer,
		`{"kind":"kernel","start":"2026-12-09T06:00:00Z","end":"2026-12-09T07:00:00Z","body":{"size":1}}`)
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"error":       map[string]any{"code": CodeStoreUnavailable, "message": "opensearch: not configured", "store": "opensearch"},
		"server_time": testServerTime,
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
	rec = send(t, a, http.MethodGet, "/dataplane/v1/prometheus/api/v1/query?query=up", CallerGrafana, "")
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
	send(t, a, http.MethodGet, "/dataplane/v1/workloads/some-uid", CallerSaFEAPIServer, "")
	send(t, a, http.MethodGet, "/dataplane/v1/retention", "", "")
	send(t, a, http.MethodGet, "/dataplane/v1/retention", "made-up", "")
	send(t, a, http.MethodGet, "/dataplane/v1/nope", "made-up", "")

	want := `
# HELP dataplane_api_requests_total Requests answered, by caller, route template and status code.
# TYPE dataplane_api_requests_total counter
dataplane_api_requests_total{caller="safe-apiserver",route="/dataplane/v1/workloads/{uid}",status="503"} 1
dataplane_api_requests_total{caller="unknown",route="/dataplane/v1/retention",status="200"} 2
dataplane_api_requests_total{caller="unknown",route="unmatched",status="404"} 1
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

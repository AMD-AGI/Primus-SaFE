/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A request's store calls share one deadline, so a request is answered 503 store_timeout within RequestTimeout even
// when each store call alone may take longer.
func TestARequestHasOneDeadlineForAllItsStoreCalls(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(".").WillDelayFor(time.Second).WillReturnError(errors.New("cut"))
	cfg := testConfig()
	cfg.RequestTimeout = 30 * time.Millisecond
	a := newTestAPI(t, cfg, Stores{Postgres: pg})
	start := time.Now()
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads", CallerSaFEAPIServer, "")
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreTimeout, "postgres")
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("answered after %s, want about the 30ms request timeout", elapsed)
	}
}

func TestACallerThatWentAwayIsNotAStoreFailure(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(".").WillDelayFor(time.Second).WillReturnError(errors.New("cut"))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	req := httptest.NewRequest(http.MethodGet, "/dataplane/v1/workloads", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	if rec.Code != StatusClientClosedRequest {
		t.Errorf("status = %d, want %d", rec.Code, StatusClientClosedRequest)
	}
	if n := testutil.CollectAndCount(a.metrics.storeErrors); n != 0 {
		t.Errorf("%d store error series, want none", n)
	}
}

func TestAQueryTheDatabaseRefusesIsAnInternalError(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(".").WillReturnError(&pq.Error{Code: "42P01", Message: `relation "workload" does not exist`})
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads", CallerSaFEAPIServer, "")
	wantError(t, rec, http.StatusInternalServerError, CodeInternal, "")
	if n := testutil.CollectAndCount(a.metrics.storeErrors); n != 0 {
		t.Errorf("%d store error series, want none", n)
	}
}

func TestAPrometheusBodyOverTheLimitIsTheRequestsFault(t *testing.T) {
	var calls []forwarded
	cfg := testConfig()
	cfg.MaxBodyBytes = 16
	a := newTestAPI(t, cfg, Stores{VM: newVM(recordingVM(t, &calls))})
	req := httptest.NewRequest(http.MethodPost, "/dataplane/v1/prometheus/api/v1/query", strings.NewReader("query="+strings.Repeat("x", 100)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	e := wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	if !strings.Contains(e["message"].(string), "larger than 16 bytes") {
		t.Errorf("message = %v", e["message"])
	}
	if n := testutil.CollectAndCount(a.metrics.storeErrors); n != 0 {
		t.Errorf("%d store error series, want none", n)
	}
}

func TestThePrometheusListenerServesNothingElse(t *testing.T) {
	var calls []forwarded
	a := newTestAPI(t, testConfig(), Stores{VM: newVM(recordingVM(t, &calls))})
	h := a.PrometheusHandler()
	if rec := send(t, h, http.MethodGet, "/dataplane/v1/prometheus/api/v1/query?query=up", CallerGrafana, ""); rec.Code != http.StatusOK {
		t.Errorf("query: %d %s", rec.Code, rec.Body.String())
	}
	if rec := send(t, h, http.MethodGet, "/healthz", "", ""); rec.Code != http.StatusOK {
		t.Errorf("/healthz: %d", rec.Code)
	}
	for _, target := range []string{"/dataplane/v1/workloads", "/dataplane/v1/events", "/dataplane/v1/retention", "/metrics", "/readyz"} {
		rec := send(t, h, http.MethodGet, target, CallerGrafana, "")
		wantError(t, rec, http.StatusNotFound, CodeNotFound, "")
	}
	rec := send(t, h, http.MethodPost, "/dataplane/v1/logs/search", CallerGrafana, `{"kind":"container"}`)
	wantError(t, rec, http.StatusNotFound, CodeNotFound, "")
	if len(calls) != 1 {
		t.Errorf("VictoriaMetrics calls = %+v", calls)
	}
}

func TestRetentionDoesNotListEveryIndexForAKindWithoutPrefix(t *testing.T) {
	var (
		mu    sync.Mutex
		asked []string
	)
	cfg := testConfig()
	cfg.Logs.Kinds[LogKindService] = LogIndex{}
	os := newOpenSearch(fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		catIndices(map[string][]string{"node-": {"node-2026.12.09"}})(w, r)
	}))
	a := newTestAPI(t, cfg, Stores{OpenSearch: os})
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/retention", CallerSaFEAPIServer, ""))
	for _, item := range body["items"].([]any) {
		it := item.(map[string]any)
		if it["class"] == ClassServiceLogs && it["status"] != RetentionNotChecked {
			t.Errorf("service_logs = %v, want not_checked", it)
		}
	}
	for _, p := range asked {
		if p == "/_cat/indices/*" {
			t.Errorf("every index was listed: %v", asked)
		}
	}
}

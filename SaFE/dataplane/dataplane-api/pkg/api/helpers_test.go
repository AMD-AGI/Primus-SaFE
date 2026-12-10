/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// testNow is the clock of every test; server_time is always testServerTime.
var testNow = time.Date(2026, 12, 9, 7, 20, 0, 123_000_000, time.UTC)

const testServerTime = "2026-12-09T07:20:00.123Z"

const day = 24 * time.Hour

func testConfig() Config {
	return Config{
		Logs: LogsConfig{Kinds: map[string]LogIndex{
			LogKindContainer: {Prefix: "node-", MaxRange: 30 * day},
			LogKindKernel:    {Prefix: "dmesg-", MaxRange: 30 * day},
			LogKindEvent:     {Prefix: "k8s-event-", MaxRange: 30 * day},
			LogKindService:   {Prefix: "service-", MaxRange: 30 * day},
			LogKindProcess:   {Prefix: "process-events-", MaxRange: 14 * day},
		}},
		Retention: map[string]time.Duration{
			ClassMetrics: 30 * day, ClassContainerLogs: 30 * day, ClassKernelLogs: 30 * day, ClassServiceLogs: 30 * day,
			ClassProcessLogs: 14 * day, ClassK8sEvents: 30 * day, ClassWorkloadRecords: 0,
		},
	}
}

func newTestAPI(t *testing.T, cfg Config, stores Stores) *API {
	t.Helper()
	return New(cfg, stores, Options{Now: func() time.Time { return testNow }, Registry: prometheus.NewRegistry()})
}

// mockPostgres is a Postgres store backed by sqlmock; every expectation must be met.
func mockPostgres(t *testing.T) (*store.PostgresDB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		db.Close()
	})
	return store.NewPostgres(db, 5*time.Second), mock
}

// fakeStore serves handler and returns its URL.
func fakeStore(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newVM(url string) *store.VMClient {
	return store.NewVictoriaMetrics(store.VMConfig{URL: url, Timeout: 5 * time.Second})
}

func newOpenSearch(url string) *store.OpenSearchClient {
	c, err := store.NewOpenSearch(store.OpenSearchConfig{URL: url, Username: "reader", Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		panic(err)
	}
	return c
}

func newOpenSearchLimited(t *testing.T, url string, maxBytes int64) *store.OpenSearchClient {
	t.Helper()
	c, err := store.NewOpenSearch(store.OpenSearchConfig{URL: url, Timeout: 5 * time.Second, MaxSearchBytes: maxBytes})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func send(t *testing.T, a http.Handler, method, target, caller string, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if caller != "" {
		req.Header.Set(CallerHeader, caller)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q is not a JSON object: %v", rec.Body.String(), err)
	}
	return out
}

// wantError checks the status and the error body.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code, store string) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body.String())
	}
	body := decode(t, rec)
	e, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("body %s has no error object", rec.Body.String())
	}
	if e["code"] != code {
		t.Errorf("error.code = %v, want %s", e["code"], code)
	}
	if got, _ := e["store"].(string); got != store {
		t.Errorf("error.store = %q, want %q", got, store)
	}
	if m, _ := e["message"].(string); m == "" {
		t.Error("error.message is empty")
	}
	if body["server_time"] != testServerTime {
		t.Errorf("server_time = %v, want %s", body["server_time"], testServerTime)
	}
	return e
}

func jsonEqual(t *testing.T, got []byte, want any) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
	b, _ := json.Marshal(want)
	_ = json.Unmarshal(b, &w)
	if !reflect.DeepEqual(g, w) {
		t.Errorf("body\n got  %s\n want %s", got, b)
	}
}

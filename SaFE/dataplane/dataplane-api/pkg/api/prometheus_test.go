/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type forwarded struct {
	method, path, query, body, contentType, auth string
}

func recordingVM(t *testing.T, calls *[]forwarded) string {
	var mu sync.Mutex
	return fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*calls = append(*calls, forwarded{r.Method, r.URL.Path, r.URL.RawQuery, string(body), r.Header.Get("Content-Type"), r.Header.Get("Authorization")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream", "vmselect")
		if strings.Contains(r.URL.RawQuery, "bad") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"status":"error","errorType":"422","error":"bad query"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":["up"]}`))
	})
}

func TestPrometheusForwardsTheReadPaths(t *testing.T) {
	var calls []forwarded
	a := newTestAPI(t, testConfig(), Stores{VM: newVM(recordingVM(t, &calls) + "/select/0/prometheus")})

	for _, tc := range []struct {
		method, path, body string
		want               forwarded
	}{
		{http.MethodGet, "/api/v1/query?query=up&time=1767225600", "",
			forwarded{method: "GET", path: "/select/0/prometheus/api/v1/query", query: "query=up&time=1767225600"}},
		{http.MethodGet, "/api/v1/query_range?query=up&start=1&end=2&step=30", "",
			forwarded{method: "GET", path: "/select/0/prometheus/api/v1/query_range", query: "query=up&start=1&end=2&step=30"}},
		{http.MethodPost, "/api/v1/query_range", "query=sum(up)&start=1&end=2&step=30",
			forwarded{method: "POST", path: "/select/0/prometheus/api/v1/query_range", body: "query=sum(up)&start=1&end=2&step=30", contentType: "application/x-www-form-urlencoded"}},
		{http.MethodGet, "/api/v1/series?match[]=up", "",
			forwarded{method: "GET", path: "/select/0/prometheus/api/v1/series", query: "match[]=up"}},
		{http.MethodPost, "/api/v1/labels", "match[]=up",
			forwarded{method: "POST", path: "/select/0/prometheus/api/v1/labels", body: "match[]=up", contentType: "application/x-www-form-urlencoded"}},
		{http.MethodGet, "/api/v1/label/__name__/values", "",
			forwarded{method: "GET", path: "/select/0/prometheus/api/v1/label/__name__/values"}},
	} {
		calls = nil
		req := httptest.NewRequest(tc.method, "/dataplane/v1/prometheus"+tc.path, strings.NewReader(tc.body))
		req.Header.Set(CallerHeader, CallerGrafana)
		req.Header.Set("Authorization", "Bearer reader-token")
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"status":"success","data":["up"]}` || rec.Header().Get("X-Upstream") != "vmselect" {
			t.Errorf("%s %s: answer %d %s, want VictoriaMetrics' as it is", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get(ServerTimeHeader) != testServerTime {
			t.Errorf("%s %s: no %s", tc.method, tc.path, ServerTimeHeader)
		}
		if len(calls) != 1 || calls[0] != tc.want {
			t.Errorf("%s %s: forwarded %+v, want %+v (credentials stay here)", tc.method, tc.path, calls, tc.want)
		}
	}
}

func TestPrometheusPassesStoreErrorsThrough(t *testing.T) {
	var calls []forwarded
	a := newTestAPI(t, testConfig(), Stores{VM: newVM(recordingVM(t, &calls))})
	rec := send(t, a, http.MethodGet, "/dataplane/v1/prometheus/api/v1/query?query=bad", CallerGrafana, "")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"bad query"`) {
		t.Errorf("answer %d %s, want VictoriaMetrics' 422", rec.Code, rec.Body.String())
	}
}

func TestPrometheusOtherPathsAreNotRoutes(t *testing.T) {
	var calls []forwarded
	a := newTestAPI(t, testConfig(), Stores{VM: newVM(recordingVM(t, &calls))})
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/write"},
		{http.MethodPost, "/api/v1/import"},
		{http.MethodPost, "/api/v1/import/prometheus"},
		{http.MethodPost, "/api/v1/admin/tsdb/delete_series"},
		{http.MethodGet, "/api/v1/admin/tsdb/snapshot"},
		{http.MethodGet, "/api/v1/export"},
		{http.MethodGet, "/api/v1/status/tsdb"},
		{http.MethodGet, "/api/v1/targets"},
		{http.MethodGet, "/api/v1/query/../admin/tsdb/delete_series"},
		{http.MethodDelete, "/api/v1/series"},
		{http.MethodPut, "/api/v1/query"},
		{http.MethodGet, "/federate"},
		{http.MethodGet, ""},
	} {
		rec := send(t, a, tc.method, "/dataplane/v1/prometheus"+tc.path, CallerGrafana, "")
		wantError(t, rec, http.StatusNotFound, CodeNotFound, "")
	}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/prometheus/api/v1/label/bad-name/values", CallerGrafana, "")
	wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	if len(calls) != 0 {
		t.Errorf("forwarded %+v", calls)
	}
}

func TestPrometheusStoreDown(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{VM: newVM("http://127.0.0.1:1")})
	rec := send(t, a, http.MethodGet, "/dataplane/v1/prometheus/api/v1/query?query=up", CallerGrafana, "")
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, "victoriametrics")
}

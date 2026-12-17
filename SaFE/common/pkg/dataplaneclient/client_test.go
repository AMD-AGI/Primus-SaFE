/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dataplaneclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const proxyPrefix = "/api/v1/namespaces/primus-safe-dataplane/services/dataplane-api:http/proxy"

// clientFor builds the client as a caller does, on the core REST client of a clientset for host,
// as a cluster's client factory holds one.
func clientFor(t *testing.T, host string, opts Options) *Client {
	t.Helper()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: host})
	require.NoError(t, err)
	c, err := New(cs.CoreV1().RESTClient(), opts)
	require.NoError(t, err)
	return c
}

func newTestClient(t *testing.T, caller string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return clientFor(t, srv.URL, Options{Caller: caller})
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

const retentionBody = `{"items":[],"server_time":"2026-12-09T07:20:00.123Z"}`

func TestRequestsGoThroughTheServiceProxy(t *testing.T) {
	var got *http.Request
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		writeJSON(w, http.StatusOK, `{"items":[],"total":0,"continue":"","server_time":"2026-12-09T07:20:00.123Z"}`)
	})
	start := time.Date(2026, 12, 9, 8, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	list, err := c.ListWorkloads(context.Background(), ListWorkloadsOptions{Namespace: "team-a", Start: start, Limit: 10, Continue: "abc"})
	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, proxyPrefix+"/dataplane/v1/workloads", got.URL.Path)
	assert.Equal(t, "continue=abc&limit=10&namespace=team-a&start=2026-12-09T00%3A00%3A00Z", got.URL.RawQuery)
	assert.Equal(t, CallerAPIServer, got.Header.Get(CallerHeader))
	assert.Equal(t, "application/json", got.Header.Get("Accept"))
	assert.Equal(t, time.Date(2026, 12, 9, 7, 20, 0, 123e6, time.UTC), list.ServerTime)
	assert.NotNil(t, list.Items)
}

func TestNewRequiresARESTClient(t *testing.T) {
	_, err := New(nil, Options{Caller: CallerAPIServer})
	assert.Error(t, err)
}

func TestCallerIsOptional(t *testing.T) {
	var got *http.Request
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		writeJSON(w, http.StatusOK, retentionBody)
	})
	_, err := c.GetRetention(context.Background())
	require.NoError(t, err)
	_, sent := got.Header[http.CanonicalHeaderKey(CallerHeader)]
	assert.False(t, sent, "%s was sent without a caller", CallerHeader)
}

// proxyStatus is what the kube-apiserver answers when its service proxy cannot reach dataplane-api.
const proxyStatus = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"no endpoints available for service \"dataplane-api:http\"","reason":"ServiceUnavailable","code":503}`

// recordWaits makes the client's waits before a retry instant and records them.
func recordWaits(c *Client) *[]time.Duration {
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	return &waits
}

func TestRetriesOnceWhenTheProxyCannotReachDataplaneAPI(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		var calls atomic.Int32
		c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				writeJSON(w, status, proxyStatus)
				return
			}
			writeJSON(w, http.StatusOK, retentionBody)
		})
		waits := recordWaits(c)
		_, err := c.GetRetention(context.Background())
		require.NoError(t, err, "HTTP %d", status)
		assert.EqualValues(t, 2, calls.Load(), "HTTP %d", status)
		require.Len(t, *waits, 1)
		assert.GreaterOrEqual(t, (*waits)[0], retryBackoff)
		assert.Less(t, (*waits)[0], 2*retryBackoff)
	}
}

func TestDoesNotRetryDataplaneAPIsOwnErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusServiceUnavailable, "store_timeout"},
		{http.StatusServiceUnavailable, "store_unavailable"},
		{http.StatusInternalServerError, "internal"},
		{http.StatusInternalServerError, ""},
		{http.StatusNotImplemented, ""},
	} {
		var calls atomic.Int32
		c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			body := `{"message":"boom"}`
			if tc.code != "" {
				body = `{"error":{"code":"` + tc.code + `","message":"slow","store":"opensearch"},"server_time":"2026-12-09T07:20:00.123Z"}`
			}
			writeJSON(w, tc.status, body)
		})
		_, err := c.GetRetention(context.Background())
		var e *Error
		require.ErrorAs(t, err, &e, "%+v", tc)
		assert.Equal(t, tc.status, e.StatusCode)
		assert.Equal(t, tc.code, e.Code)
		assert.True(t, IsUnavailable(err))
		assert.EqualValues(t, 1, calls.Load(), "%+v is not retried", tc)
	}
}

func TestGivesUpAfterOneRetry(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, proxyStatus)
	})
	recordWaits(c)
	_, err := c.GetRetention(context.Background())
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, 503, e.StatusCode)
	assert.Empty(t, e.Code)
	assert.Contains(t, e.Message, "no endpoints available")
	assert.True(t, IsUnavailable(err))
	assert.EqualValues(t, 2, calls.Load())
}

func TestDoesNotRetryWhenTheCallEndsDuringTheWait(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, proxyStatus)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.GetRetention(ctx)
	require.Error(t, err)
	assert.EqualValues(t, 1, calls.Load(), "the real wait outlasts the call, so there is no retry")
}

func TestRetriesOnceOnATransportError(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		writeJSON(w, http.StatusOK, retentionBody)
	})
	_, err := c.GetRetention(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestDoesNotRetryARefusal(t *testing.T) {
	for _, tc := range []struct {
		status int
		header string
		check  func(error) bool
	}{
		{http.StatusTooManyRequests, "3", IsTooManyRequests},
		{http.StatusBadRequest, "", func(err error) bool { return !IsUnavailable(err) }},
		{http.StatusNotFound, "", IsNotFound},
	} {
		var calls atomic.Int32
		c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			writeJSON(w, tc.status, `{"error":{"code":"some_code","message":"no"},"server_time":"2026-12-09T07:20:00.123Z"}`)
		})
		_, err := c.GetRetention(context.Background())
		assert.True(t, tc.check(err), "%d: %v", tc.status, err)
		assert.EqualValues(t, 1, calls.Load(), "%d was retried", tc.status)
		var e *Error
		require.ErrorAs(t, err, &e)
		assert.Equal(t, "some_code", e.Code)
		if tc.header != "" {
			assert.Equal(t, 3*time.Second, e.RetryAfter)
		}
	}
}

func TestReadsTheKubeAPIServersStatus(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"services \"dataplane-api\" is forbidden","reason":"Forbidden","code":403}`)
	})
	_, err := c.GetRetention(context.Background())
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusForbidden, e.StatusCode)
	assert.Equal(t, `services "dataplane-api" is forbidden`, e.Message)
	assert.False(t, IsUnavailable(err))
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	defer close(release)

	c := clientFor(t, srv.URL, Options{Caller: CallerAPIServer, Timeout: 50 * time.Millisecond})
	begin := time.Now()
	_, err := c.GetRetention(context.Background())
	assert.True(t, IsUnavailable(err), "%v", err)
	assert.Less(t, time.Since(begin), 5*time.Second, "the default timeout did not apply")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c = clientFor(t, srv.URL, Options{Caller: CallerAPIServer, Timeout: time.Hour})
	begin = time.Now()
	_, err = c.GetRetention(ctx)
	assert.Error(t, err)
	assert.Less(t, time.Since(begin), 5*time.Second, "the context deadline did not apply")
}

func TestIsUnavailable(t *testing.T) {
	assert.False(t, IsUnavailable(nil))
	assert.False(t, IsUnavailable(context.Canceled))
	assert.True(t, IsUnavailable(errors.New("connection refused")))
	assert.True(t, IsUnavailable(&Error{StatusCode: 502}))
	assert.False(t, IsUnavailable(&Error{StatusCode: 429}))
}

func TestWorkloadKeysStayOneSegment(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an invalid key was sent")
	})
	for _, key := range []string{"", ".", "..", "a/b", "../retention", "a?b"} {
		_, err := c.GetWorkload(context.Background(), key)
		assert.Error(t, err, key)
		_, err = c.ListWorkloadInstances(context.Background(), key)
		assert.Error(t, err, key)
		_, err = c.GetTrainingMetrics(context.Background(), key)
		assert.Error(t, err, key)
		_, err = c.ListTrainingPoints(context.Background(), key, TrainingPointsOptions{})
		assert.Error(t, err, key)
	}
}

func TestTrainingCallsPassTheErrorOn(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, `{"error":{"code":"not_found","message":"no workload"}}`)
	})
	_, err := c.GetTrainingMetrics(context.Background(), "w1")
	assert.True(t, IsNotFound(err), "%v", err)
	_, err = c.ListTrainingPoints(context.Background(), "w1", TrainingPointsOptions{Continue: "tok"})
	assert.True(t, IsNotFound(err), "%v", err)
}

func TestGetAlertRefusesIDsThatAreNot(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an invalid id was sent")
	})
	for _, id := range []int64{0, -1} {
		_, err := c.GetAlert(context.Background(), id)
		assert.Error(t, err, id)
	}
}

func TestAlertCallsReturnTheServersError(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, `{"error":{"code":"not_found","message":"no alert 9"},"server_time":"2026-12-09T07:20:00.123Z"}`)
	})
	var e *Error
	_, err := c.GetAlert(context.Background(), 9)
	require.True(t, errors.As(err, &e), "GetAlert: %v", err)
	assert.Equal(t, "not_found", e.Code)
	_, err = c.ListAlerts(context.Background(), ListAlertsOptions{})
	require.True(t, errors.As(err, &e), "ListAlerts: %v", err)
}

func TestListAlertsSendsEveryFilter(t *testing.T) {
	var got url.Values
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		writeJSON(w, http.StatusOK, `{"items":[],"continue":"","server_time":"2026-12-09T07:20:00.123Z"}`)
	})
	_, err := c.ListAlerts(context.Background(), ListAlertsOptions{Status: AlertFiring, Severity: "critical", Source: "metric",
		AlertName: "GPUHang", Node: "node-02", Workload: "w-1", Fingerprint: "fp-1", End: at("2026-12-09T08:00:00Z"), Continue: "c"})
	require.NoError(t, err)
	assert.Equal(t, url.Values{"status": {"firing"}, "severity": {"critical"}, "source": {"metric"}, "alert_name": {"GPUHang"},
		"node": {"node-02"}, "workload": {"w-1"}, "fingerprint": {"fp-1"}, "end": {"2026-12-09T08:00:00Z"}, "continue": {"c"}}, got)
}

func TestDoRefusesDotSegments(t *testing.T) {
	var hits atomic.Int32
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, http.StatusOK, `{}`)
	})
	for _, p := range []string{"/../../../../../../../api/v1/secrets", "/workloads/..", "/./workloads", "workloads", ""} {
		_, err := c.Do(context.Background(), http.MethodGet, p, nil, nil, "")
		assert.Error(t, err, p)
	}
	assert.Zero(t, hits.Load())
}

func TestDoForwardsTheContentType(t *testing.T) {
	var got *http.Request
	var body []byte
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		body, _ = io.ReadAll(r.Body)
		writeJSON(w, http.StatusOK, `{"status":"success","data":[]}`)
	})
	_, err := c.Do(context.Background(), http.MethodPost, "/prometheus/api/v1/query", nil,
		[]byte("query=up"), "application/x-www-form-urlencoded")
	require.NoError(t, err)
	assert.Equal(t, proxyPrefix+"/dataplane/v1/prometheus/api/v1/query", got.URL.Path)
	assert.Equal(t, "application/x-www-form-urlencoded", got.Header.Get("Content-Type"))
	assert.Equal(t, "query=up", string(body))
}

func TestErrorKeepsTheRawBody(t *testing.T) {
	raw := `{"status":"error","errorType":"bad_data","error":"1:5: parse error: unexpected end of input"}`
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnprocessableEntity, raw)
	})
	_, err := c.Do(context.Background(), http.MethodGet, "/prometheus/api/v1/query", nil, nil, "")
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, http.StatusUnprocessableEntity, e.StatusCode)
	assert.Equal(t, raw, string(e.Body))
}

func TestHourlyStatsNeedADimensionAndARange(t *testing.T) {
	c := newTestClient(t, CallerAPIServer, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an invalid request was sent")
	})
	start, end := time.Now().Add(-time.Hour), time.Now()
	for _, dimension := range []string{"", "workloads", "label", "../overview"} {
		_, err := c.GetGPUHourlyStats(context.Background(), dimension, HourlyStatsOptions{Start: start, End: end})
		assert.Error(t, err, dimension)
	}
	_, err := c.GetGPUHourlyStats(context.Background(), DimensionCluster, HourlyStatsOptions{End: end})
	assert.Error(t, err)
}

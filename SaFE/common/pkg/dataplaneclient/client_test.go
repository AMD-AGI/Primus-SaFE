/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dataplaneclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

const proxyPrefix = "/api/v1/namespaces/primus-safe-dataplane/services/dataplane-api:http/proxy"

func newTestClient(t *testing.T, caller string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := NewForConfig(&rest.Config{Host: srv.URL}, Options{Caller: caller})
	require.NoError(t, err)
	return c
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

func TestNewRequiresACaller(t *testing.T) {
	_, err := NewForConfig(&rest.Config{Host: "http://127.0.0.1:1"}, Options{})
	assert.Error(t, err)
}

func TestRetriesOnceOnAServerError(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			writeJSON(w, http.StatusServiceUnavailable, `{"error":{"code":"store_unavailable","message":"x","store":"postgres"},"server_time":"2026-12-09T07:20:00.123Z"}`)
			return
		}
		writeJSON(w, http.StatusOK, retentionBody)
	})
	_, err := c.GetRetention(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load())
}

func TestGivesUpAfterOneRetry(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, `{"error":{"code":"store_timeout","message":"slow","store":"opensearch"},"server_time":"2026-12-09T07:20:00.123Z"}`)
	})
	_, err := c.GetRetention(context.Background())
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, &Error{StatusCode: 503, Code: "store_timeout", Message: "slow", Store: "opensearch",
		ServerTime: time.Date(2026, 12, 9, 7, 20, 0, 123e6, time.UTC)}, e)
	assert.True(t, IsUnavailable(err))
	assert.EqualValues(t, 2, calls.Load())
}

func TestRetriesOnceOnATransportError(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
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
		{http.StatusTooManyRequests, "3", IsRateLimited},
		{http.StatusBadRequest, "", func(err error) bool { return !IsUnavailable(err) }},
		{http.StatusNotFound, "", IsNotFound},
	} {
		var calls atomic.Int32
		c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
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
	c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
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

	c, err := NewForConfig(&rest.Config{Host: srv.URL}, Options{Caller: CallerDebugAgent, Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	begin := time.Now()
	_, err = c.GetRetention(context.Background())
	assert.True(t, IsUnavailable(err), "%v", err)
	assert.Less(t, time.Since(begin), 5*time.Second, "the default timeout did not apply")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c, _ = NewForConfig(&rest.Config{Host: srv.URL}, Options{Caller: CallerDebugAgent, Timeout: time.Hour})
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
	c := newTestClient(t, CallerDebugAgent, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an invalid key was sent")
	})
	for _, key := range []string{"", ".", "..", "a/b", "../retention", "a?b"} {
		_, err := c.GetWorkload(context.Background(), key)
		assert.Error(t, err, key)
		_, err = c.ListWorkloadInstances(context.Background(), key)
		assert.Error(t, err, key)
	}
}

func TestGPUWindowIsBatched(t *testing.T) {
	var sizes []int
	c := newTestClient(t, CallerJobManager, func(w http.ResponseWriter, r *http.Request) {
		var req GPUWindowRequest
		require.NoError(t, decodeJSON(r, &req))
		sizes = append(sizes, len(req.WorkloadUIDs))
		writeJSON(w, http.StatusOK, `{"workloads":[{"uid":"`+req.WorkloadUIDs[0]+`","overall":{"max":1,"avg":1,"samples":1,"expected_samples":30},"nodes":[]}],"server_time":"2026-12-09T07:20:00.123Z"}`)
	})
	uids := make([]string, 2*GPUWindowBatchSize+1)
	for i := range uids {
		uids[i] = "u" + string(rune('a'+i%26))
	}
	got, err := c.GetWorkloadGPUWindow(context.Background(), uids, "30m", "1m")
	require.NoError(t, err)
	assert.Equal(t, []int{GPUWindowBatchSize, GPUWindowBatchSize, 1}, sizes)
	assert.Len(t, got, 3)

	got, err = c.GetWorkloadGPUWindow(context.Background(), nil, "30m", "1m")
	require.NoError(t, err)
	assert.Empty(t, got)
}

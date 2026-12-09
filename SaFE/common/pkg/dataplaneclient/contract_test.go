/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dataplaneclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

// contractDir is dataplane-api's own samples, which its handler tests answer: read in place so
// there is one copy for both sides.
var contractDir = filepath.Join("..", "..", "..", "dataplane", "dataplane-api", "testdata", "contract")

type contractSample struct {
	Request struct {
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Query  string          `json:"query"`
		Caller string          `json:"caller"`
		Body   json.RawMessage `json:"body"`
	} `json:"request"`
	Response struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"response"`
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

// contractCalls make the request of each sample through the typed method.
var contractCalls = map[string]func(ctx context.Context, c *Client) (any, error){
	"gpu_window": func(ctx context.Context, c *Client) (any, error) {
		return c.GPUWindow(ctx, GPUWindowRequest{WorkloadUIDs: []string{"c41b7e2a-58d3-4f0a-9b6e-3a2d1f0e9c84", "9f2d6c31-7a4b-4c8e-b1d0-5e6f7a8b9c0d"},
			Window: "30m", Step: "1m"})
	},
	"workloads_list": func(ctx context.Context, c *Client) (any, error) {
		return c.ListWorkloads(ctx, ListWorkloadsOptions{Namespace: "team-a", Limit: 2})
	},
	"workload_get": func(ctx context.Context, c *Client) (any, error) {
		return c.GetWorkload(ctx, "train-x7k2p")
	},
	"workload_instances": func(ctx context.Context, c *Client) (any, error) {
		return c.ListWorkloadInstances(ctx, "train-x7k2p")
	},
	"events_list": func(ctx context.Context, c *Client) (any, error) {
		return c.ListEvents(ctx, ListEventsOptions{Namespace: "team-a", PodName: "train-x7k2p-worker-0",
			Start: at("2026-12-09T00:00:00Z"), End: at("2026-12-09T08:00:00Z"), Limit: 50})
	},
	"logs_search": func(ctx context.Context, c *Client) (any, error) {
		return c.SearchLogs(ctx, LogSearchRequest{Kind: LogKindKernel, Start: at("2026-12-08T22:00:00Z"), End: at("2026-12-09T02:00:00Z"),
			Body: json.RawMessage(`{"size":1,"sort":[{"@timestamp":"desc"}],"query":{"bool":{"filter":[{"term":{"_HOSTNAME":"node-01"}}]}}}`)})
	},
	"retention": func(ctx context.Context, c *Client) (any, error) {
		return c.GetRetention(ctx)
	},
	"error_store_unavailable": func(ctx context.Context, c *Client) (any, error) {
		return c.ListEvents(ctx, ListEventsOptions{Namespace: "team-a"})
	},
	"error_invalid_argument": func(ctx context.Context, c *Client) (any, error) {
		return c.SearchLogs(ctx, LogSearchRequest{Kind: "audit", Start: at("2026-12-09T00:00:00Z"), End: at("2026-12-09T01:00:00Z"),
			Body: json.RawMessage(`{"size":10}`)})
	},
	"error_rate_limited": func(ctx context.Context, c *Client) (any, error) {
		return c.GetRetention(ctx)
	},
}

// serverOnly are the samples of routes this client has no method for: Grafana reads the
// Prometheus API itself.
var serverOnly = map[string]bool{"prometheus_query": true}

func TestContractSamples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(contractDir, "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files, "no samples in %s", contractDir)
	seen := map[string]bool{}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		seen[name] = true
		if serverOnly[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			s := readSample(t, file)
			call := contractCalls[name]
			require.NotNil(t, call, "no client call for sample %s", name)

			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, s.Request.Method, r.Method)
				assert.Equal(t, proxyPrefix+s.Request.Path, r.URL.Path)
				wantQuery, _ := url.ParseQuery(s.Request.Query)
				assert.Equal(t, wantQuery, r.URL.Query())
				assert.Equal(t, s.Request.Caller, r.Header.Get(CallerHeader))
				body, _ := io.ReadAll(r.Body)
				if len(s.Request.Body) > 0 {
					assert.Equal(t, normalized(t, s.Request.Body), normalized(t, body), "request body")
				} else {
					assert.Empty(t, body)
				}
				for k, v := range s.Response.Headers {
					w.Header().Set(k, v)
				}
				writeJSON(w, s.Response.Status, string(s.Response.Body))
			}))
			defer srv.Close()
			c, err := NewForConfig(&rest.Config{Host: srv.URL}, Options{Caller: s.Request.Caller})
			require.NoError(t, err)

			got, err := call(context.Background(), c)
			if s.Response.Status >= 400 {
				var e *Error
				require.True(t, errors.As(err, &e), "error = %v, want an *Error", err)
				assert.Equal(t, normalized(t, s.Response.Body), normalized(t, mustJSON(t, errorAsBody(e))))
				if ra := s.Response.Headers["Retry-After"]; ra != "" {
					assert.Equal(t, ra, strconv.Itoa(int(e.RetryAfter/time.Second)), "Retry-After")
				}
				return
			}
			require.NoError(t, err)
			assert.EqualValues(t, 1, calls.Load())
			assert.Equal(t, normalized(t, s.Response.Body), normalized(t, mustJSON(t, got)),
				"the client's types lose or change fields of the answer")
		})
	}
	for name := range contractCalls {
		assert.True(t, seen[name], "no sample for %s", name)
	}
}

// The existing callers decode the window with robustclient; the new answer must decode the same.
func TestGPUWindowSampleDecodesWithRobustClient(t *testing.T) {
	s := readSample(t, filepath.Join(contractDir, "gpu_window.json"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, string(s.Response.Body))
	}))
	defer srv.Close()
	rc := robustclient.NewClient(robustclient.ClientConfig{Timeout: 5 * time.Second, ServiceToken: func() string { return "" }})
	rc.RegisterCluster("c1", srv.URL)
	got, err := rc.ForCluster("c1").GetWorkloadGPUWindow(context.Background(), []string{"c41b7e2a-58d3-4f0a-9b6e-3a2d1f0e9c84"}, "30m", "1m")
	require.NoError(t, err)
	want := []robustclient.WorkloadGPUWindow{{
		UID:     "c41b7e2a-58d3-4f0a-9b6e-3a2d1f0e9c84",
		Overall: robustclient.GPUWindowOverall{Max: 50, Avg: 40, Samples: 2, ExpectedSamples: 30},
		Nodes:   []robustclient.GPUWindowNode{{Node: "node-01", Max: 60, Samples: 2}, {Node: "node-02", Max: 40, Samples: 2}},
	}}
	assert.Equal(t, want, got)
}

func readSample(t *testing.T, file string) *contractSample {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var s contractSample
	require.NoError(t, json.Unmarshal(data, &s))
	return &s
}

func errorAsBody(e *Error) map[string]any {
	detail := map[string]any{"code": e.Code, "message": e.Message}
	if e.Store != "" {
		detail["store"] = e.Store
	}
	return map[string]any{"error": detail, "server_time": e.ServerTime}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func decodeJSON(r *http.Request, v any) error {
	return json.NewDecoder(r.Body).Decode(v)
}

// normalized decodes JSON and rewrites every RFC 3339 time to one form, so "06:00:00.000Z" and
// "06:00:00Z" compare equal: they are one instant.
func normalized(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&v), "%s", data)
	return normalize(v)
}

func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
	case string:
		if ts, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return ts.UTC().Format(time.RFC3339Nano)
		}
	}
	return v
}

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
	"workloads_list": func(ctx context.Context, c *Client) (any, error) {
		return c.ListWorkloads(ctx, ListWorkloadsOptions{Namespace: "team-a", Limit: 3})
	},
	"workload_get": func(ctx context.Context, c *Client) (any, error) {
		return c.GetWorkload(ctx, "train-x7k2p")
	},
	"workload_instances": func(ctx context.Context, c *Client) (any, error) {
		return c.ListWorkloadInstances(ctx, "train-x7k2p")
	},
	"training_metrics": func(ctx context.Context, c *Client) (any, error) {
		return c.GetTrainingMetrics(ctx, "train-x7k2p")
	},
	"training_points": func(ctx context.Context, c *Client) (any, error) {
		return c.ListTrainingPoints(ctx, "train-x7k2p", TrainingPointsOptions{Source: "log", Limit: 2})
	},
	"events_list": func(ctx context.Context, c *Client) (any, error) {
		return c.ListEvents(ctx, ListEventsOptions{Namespace: "team-a", PodName: "train-x7k2p-worker-0",
			Start: at("2026-12-09T00:00:00Z"), End: at("2026-12-09T08:00:00Z"), Limit: 50})
	},
	"events_workload": func(ctx context.Context, c *Client) (any, error) {
		return c.ListEvents(ctx, ListEventsOptions{Workload: "train-x7k2p", Start: at("2026-12-09T00:00:00Z")})
	},
	"alerts_list": func(ctx context.Context, c *Client) (any, error) {
		return c.ListAlerts(ctx, ListAlertsOptions{Node: "node-02", Start: at("2026-12-09T00:00:00Z"), Limit: 50})
	},
	"alerts_latest": func(ctx context.Context, c *Client) (any, error) {
		return c.ListAlerts(ctx, ListAlertsOptions{Latest: true, Status: AlertFiring, Start: at("2026-12-02T00:00:00Z"), Limit: 50})
	},
	"alert_get": func(ctx context.Context, c *Client) (any, error) {
		return c.GetAlert(ctx, 1042)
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
	"error_overloaded": func(ctx context.Context, c *Client) (any, error) {
		return c.GetRetention(ctx)
	},
	"gpu_hourly_stats_workload": func(ctx context.Context, c *Client) (any, error) {
		return c.GetGPUHourlyStats(ctx, DimensionWorkload, HourlyStatsOptions{Namespace: "team-a", WorkloadName: "train-x7k2p",
			Start: at("2026-12-09T05:00:00Z"), End: at("2026-12-09T07:00:00Z"), OrderBy: "time", OrderDirection: "desc"})
	},
	"gpu_hourly_stats_node": func(ctx context.Context, c *Client) (any, error) {
		return c.GetGPUHourlyStats(ctx, DimensionNode, HourlyStatsOptions{Node: "node-01",
			Start: at("2026-12-09T05:00:00Z"), End: at("2026-12-09T07:00:00Z"), OrderDirection: "asc", PageSize: 24})
	},
	"gpu_overview": func(ctx context.Context, c *Client) (any, error) {
		return c.GetGPUOverview(ctx)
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
				_, sent := r.Header[http.CanonicalHeaderKey(CallerHeader)]
				assert.Equal(t, s.Request.Caller != "", sent, "%s sent", CallerHeader)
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
			c := clientFor(t, srv.URL, Options{Caller: s.Request.Caller})

			got, err := call(context.Background(), c)
			if s.Response.Status >= 400 {
				var e *Error
				require.True(t, errors.As(err, &e), "error = %v, want an *Error", err)
				if s.Response.Status < 500 {
					assert.EqualValues(t, 1, calls.Load(), "a %d was retried", s.Response.Status)
				}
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

// The stop of an instance and of a workload decode into Stop, and "stop": null into nil.
func TestContractSamplesDecodeStops(t *testing.T) {
	var instances InstanceList
	require.NoError(t, json.Unmarshal(readSample(t, filepath.Join(contractDir, "workload_instances.json")).Response.Body, &instances))
	require.Len(t, instances.Items, 3)
	assert.Nil(t, instances.Items[0].Stop)
	ts := at("2026-12-09T06:30:00Z")
	assert.Equal(t, &Stop{Kind: StopPreempted, Actor: "scheduler", Time: &ts,
		Message: "default-scheduler: preempting to accommodate a higher priority pod"}, instances.Items[2].Stop)

	var list WorkloadList
	require.NoError(t, json.Unmarshal(readSample(t, filepath.Join(contractDir, "workloads_list.json")).Response.Body, &list))
	require.Len(t, list.Items, 3)
	assert.Nil(t, list.Items[0].Stop)
	ts = at("2026-12-08T21:05:10Z")
	assert.Equal(t, &Stop{Kind: StopManual, Actor: "user:carol", Time: &ts, Message: "the workload is stopped by carol"}, list.Items[1].Stop)

	// A stop whose time is not known decodes with a nil Time, and an absent stop field as nil too.
	var in Instance
	require.NoError(t, json.Unmarshal([]byte(`{"pod_uid":"p","stop":{"kind":"deleted","actor":"","time":null,"message":""}}`), &in))
	assert.Equal(t, &Stop{Kind: StopDeleted}, in.Stop)
	b, err := json.Marshal(Instance{PodUID: "p"})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"stop":null`)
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

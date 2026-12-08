/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
)

func TestGlobalForwardSendsOnlyTheListedEnrichedSeries(t *testing.T) {
	local, global := newCollector(t), newCollector(t)
	h := NewHandler(attributedTo("uid-1"), Options{
		ForwardURL:           local.server.URL,
		GlobalForwardURL:     global.server.URL,
		GlobalForwardMetrics: []string{"workload_gpu_utilization"},
		GlobalInsecure:       true,
	})
	other := gpuSeries("node-1", "0")
	other.Labels[0].Value = "gpu_power"
	rec := httptest.NewRecorder()
	h.HandleRemoteWrite(rec, writeRequest(gpuSeries("node-1", "0"), other))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := strings.Join(global.sorted(), ","); got != "workload_gpu_utilization" {
		t.Errorf("global got %q, want only workload_gpu_utilization", got)
	}
	if got := strings.Join(local.sorted(), ","); got != "workload_gpu_power,workload_gpu_utilization" {
		t.Errorf("local got %q", got)
	}

	stats := httptest.NewRecorder()
	h.HandleStats(stats, httptest.NewRequest(http.MethodGet, "/api/v1/metrics/stats", nil))
	if body := stats.Body.String(); !strings.Contains(body, "received_total: 2") || !strings.Contains(body, "cache_pods: 0") {
		t.Errorf("stats = %q", body)
	}
}

func TestFilterByNameKeepsListedNamesOnly(t *testing.T) {
	h := NewHandler(stubLookup{}, Options{GlobalForwardURL: "http://global", GlobalForwardMetrics: []string{"a"}})
	got := h.filterByName([]prompb.TimeSeries{
		{Labels: []prompb.Label{{Name: "__name__", Value: "a"}}},
		{Labels: []prompb.Label{{Name: "__name__", Value: "b"}}},
		{Labels: []prompb.Label{{Name: "job", Value: "a"}}},
	})
	if len(got) != 1 || got[0].Labels[0].Value != "a" {
		t.Errorf("filterByName = %+v", got)
	}
}

func TestRemoteWriteRejectsMalformedBodies(t *testing.T) {
	h := NewHandler(stubLookup{}, Options{})
	for name, body := range map[string][]byte{
		"not snappy":   []byte("plain text"),
		"not protobuf": snappy.Encode(nil, []byte{0x0a, 0xff, 0xff}),
	} {
		rec := httptest.NewRecorder()
		h.HandleRemoteWrite(rec, httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

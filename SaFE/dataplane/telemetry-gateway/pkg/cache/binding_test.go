/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const bindingVector = `{"status":"success","data":{"resultType":"vector","result":[
	{"metric":{"__name__":"autopilot_gpu_pod_binding","hostname":"n1","node":"vk-pool-a","pool":"pool-a","gpu_id":"0","gpu_uuid":"GPU-0","pod":"train-0","namespace":"ws1","container":"main","pod_uuid":"p1","primus_safe_workload_uid":"w1","primus_safe_workload_id":"train"},"value":[1700000000,"1"]},
	{"metric":{"hostname":"n1","node":"vk-pool-a","gpu_bdf":"0000:02:00.0","pod_uuid":"p2"},"value":[1700000000,"1"]},
	{"metric":{"hostname":"n1","gpu_id":"3","pod_uuid":"p3"},"value":[1700000000,"0"]},
	{"metric":{"node":"vk-pool-a","gpu_id":"4","pod_uuid":"p4"},"value":[1700000000,"1"]},
	{"metric":{"hostname":"n1","gpu_id":"5"},"value":[1700000000,"1"]}
]}}`

func bindingServer(t *testing.T, fail *atomic.Bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("query"); got != DefaultBindingMetric {
			t.Errorf("query = %q", got)
		}
		if fail != nil && fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(bindingVector))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBindingFetchKeepsOnlyUsableBoundSamples(t *testing.T) {
	srv := bindingServer(t, nil)
	s := newBindingSource(BindingConfig{QueryURL: srv.URL + "/api/v1/query"})

	got, err := s.fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []gpuBinding{
		{node: "n1", index: "0", podUID: "p1", workloadUID: "w1"},
		{node: "n1", address: "0000:02:00.0", podUID: "p2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bindings = %+v\nwant %+v", got, want)
	}
}

func TestBindingFetchRejectsBadResponses(t *testing.T) {
	for name, body := range map[string]string{
		"error status": `{"status":"error","error":"parse error"}`,
		"matrix":       `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
		"not json":     `<html>`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(body))
		}))
		s := newBindingSource(BindingConfig{QueryURL: srv.URL})
		if _, err := s.fetch(context.Background()); err == nil {
			t.Errorf("%s: no error", name)
		}
		srv.Close()
	}
}

func TestBindingKeepsLastResultOnlyWithinMaxStale(t *testing.T) {
	var fail atomic.Bool
	srv := bindingServer(t, &fail)
	s := newBindingSource(BindingConfig{QueryURL: srv.URL, MaxStale: 10 * time.Minute})
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	ctx := context.Background()

	if got := s.current(ctx); len(got) != 2 {
		t.Fatalf("first refresh = %d bindings, want 2", len(got))
	}

	fail.Store(true)
	before := BindingQueryFailures()
	now = now.Add(9 * time.Minute)
	if got := s.current(ctx); len(got) != 2 {
		t.Errorf("refresh within max stale = %d bindings, want the last 2", len(got))
	}
	now = now.Add(2 * time.Minute)
	if got := s.current(ctx); got != nil {
		t.Errorf("refresh past max stale = %+v, want none", got)
	}
	if got := BindingQueryFailures() - before; got != 2 {
		t.Errorf("failures counted = %d, want 2", got)
	}

	// A later success is used at once.
	fail.Store(false)
	if got := s.current(ctx); len(got) != 2 {
		t.Errorf("recovered refresh = %d bindings, want 2", len(got))
	}
}

func TestBindingOverlayBeatsContainerdAttribution(t *testing.T) {
	containerd := &WorkloadInfo{WorkloadUID: "from-containerd"}
	byWorkload := map[string]*WorkloadInfo{"w1": {WorkloadUID: "root-1", AncestorUIDs: []string{"w1"}}}
	byPod := map[string]*WorkloadInfo{"p2": {WorkloadUID: "pod-2-owner"}}
	gpuIndex := map[string]string{
		AddressKey("n1", "0000:01:00.0"): "0",
		AddressKey("n1", "0000:02:00.0"): "1",
		AddressKey("n2", "0000:01:00.0"): "0",
	}
	bindings := []gpuBinding{
		// Names the index only: the address with that index is overridden too.
		{node: "n1", index: "0", podUID: "p1", workloadUID: "w1"},
		// Names the address only and resolves through the pod.
		{node: "n1", address: "0000:02:00.0", podUID: "p2"},
		// Resolves to nothing and is ignored.
		{node: "n1", index: "7", podUID: "p9", workloadUID: "w9"},
	}

	overlay, used := buildBindingOverlay(bindings, byWorkload, byPod, gpuIndex)
	if used != 2 {
		t.Errorf("used = %d, want 2", used)
	}

	addressMap := map[string]*WorkloadInfo{
		AddressKey("n1", "0000:01:00.0"): containerd,
		AddressKey("n2", "0000:01:00.0"): containerd,
	}
	deviceMap := map[string]*WorkloadInfo{"n1:0": containerd}
	overlay.apply(addressMap, deviceMap)

	for key, want := range map[string]string{
		AddressKey("n1", "0000:01:00.0"): "root-1",
		AddressKey("n1", "0000:02:00.0"): "pod-2-owner",
		// The same slot on another node keeps its own attribution.
		AddressKey("n2", "0000:01:00.0"): "from-containerd",
	} {
		if got := addressMap[key]; got == nil || got.WorkloadUID != want {
			t.Errorf("address %s -> %+v, want %s", key, got, want)
		}
	}
	for key, want := range map[string]string{"n1:0": "root-1", "n1:1": "pod-2-owner"} {
		if got := deviceMap[key]; got == nil || got.WorkloadUID != want {
			t.Errorf("device %s -> %+v, want %s", key, got, want)
		}
	}
	if _, ok := deviceMap["n1:7"]; ok {
		t.Error("an unresolved binding was applied")
	}
}

func TestEnableBindingsWithoutURLIsANoOp(t *testing.T) {
	c := NewWorkloadCache(nil, time.Minute)
	c.EnableBindings(BindingConfig{})
	if len(c.bindings) != 0 {
		t.Fatal("bindings enabled without a query URL")
	}
	if bindings, workloads, err := c.loadBindingSource(context.Background()); err != nil || bindings != nil || workloads != nil {
		t.Errorf("bindings = %+v, %+v, %v; want none", bindings, workloads, err)
	}
}

func TestWriteBindingMetrics(t *testing.T) {
	var buf bytes.Buffer
	WriteBindingMetrics(&buf)
	for _, want := range []string{
		"# TYPE telemetry_gateway_gpu_binding_query_failures_total counter\n",
		"# TYPE telemetry_gateway_gpu_binding_entries gauge\n",
		"\ntelemetry_gateway_gpu_binding_entries ",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, buf.String())
		}
	}
}

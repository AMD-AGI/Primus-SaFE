/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

func TestParseGPUWindowRequest(t *testing.T) {
	many := make([]string, gpuWindowMaxUIDs+1)
	for i := range many {
		many[i] = fmt.Sprintf("w%d", i)
	}
	for _, tc := range []struct {
		name    string
		req     GPUWindowRequest
		wantErr string
	}{
		{"valid", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "30m", Step: "1m"}, ""},
		{"bounds inclusive", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "24h", Step: "10m"}, ""},
		{"no uids", GPUWindowRequest{Window: "30m", Step: "1m"}, "workload_uids is empty"},
		{"blank uid", GPUWindowRequest{WorkloadUIDs: []string{"a", " "}, Window: "30m", Step: "1m"}, "empty uid"},
		{"too many uids", GPUWindowRequest{WorkloadUIDs: many, Window: "30m", Step: "1m"}, "at most 200"},
		{"window too short", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "4m", Step: "1m"}, "window"},
		{"window too long", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "25h", Step: "5m"}, "window"},
		{"step too small", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "30m", Step: "20s"}, "step"},
		{"step too large", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "1h", Step: "15m"}, "step"},
		{"not a multiple", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "30m", Step: "7m"}, "whole multiple"},
		{"bad window", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "half an hour", Step: "1m"}, "window"},
		{"missing step", GPUWindowRequest{WorkloadUIDs: []string{"a"}, Window: "30m"}, "step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseGPUWindowRequest(&tc.req)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestParseGPUWindowRequestDedupesUIDs(t *testing.T) {
	q, err := parseGPUWindowRequest(&GPUWindowRequest{WorkloadUIDs: []string{"b", "a", " b "}, Window: "30m", Step: "1m"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"b", "a"}; !reflect.DeepEqual(q.uids, want) {
		t.Errorf("uids = %v, want %v", q.uids, want)
	}
	if q.expectedSamples() != 30 {
		t.Errorf("expected samples = %d, want 30", q.expectedSamples())
	}
}

func windowSeries(uid, node string, t0 time.Time, values ...float64) store.Series {
	s := store.Series{Labels: map[string]string{"workload_uid": uid, "node": node}}
	for i, v := range values {
		if math.IsNaN(v) {
			continue
		}
		s.Points = append(s.Points, store.Point{Time: t0.Add(time.Duration(i) * time.Minute), Value: v})
	}
	return s
}

func TestAggregateGPUWindow(t *testing.T) {
	t0 := time.Unix(1767225600, 0)
	gap := math.NaN()
	got := aggregateGPUWindow([]string{"w2", "w1", "w3"}, []store.Series{
		windowSeries("w1", "n2", t0, 30, gap, 70),
		windowSeries("w1", "n1", t0, 10, 30, 50),
		windowSeries("w2", "n1", t0, gap, 0, gap),
		windowSeries("w3", "n1", t0),
		windowSeries("", "n1", t0, 99),
	}, 30)

	if len(got) != 2 {
		t.Fatalf("workloads = %+v, want w2 and w1 only", got)
	}
	w2, w1 := got[0], got[1]
	if w2.UID != "w2" || w1.UID != "w1" {
		t.Fatalf("order = %s, %s, want the request's", w2.UID, w1.UID)
	}

	// Per timestamp the node mean is 20, 30 and 60.
	if o := w1.Overall; o.Max != 60 || o.Samples != 3 || o.ExpectedSamples != 30 || math.Abs(o.Avg-110.0/3) > 1e-9 {
		t.Errorf("w1 overall = %+v", o)
	}
	wantNodes := []GPUWindowNode{{Node: "n1", Max: 50, Samples: 3}, {Node: "n2", Max: 70, Samples: 2}}
	if !reflect.DeepEqual(w1.Nodes, wantNodes) {
		t.Errorf("w1 nodes = %+v, want %+v", w1.Nodes, wantNodes)
	}

	// An idle workload reports a zero it measured, not one filled in.
	if o := w2.Overall; o.Max != 0 || o.Avg != 0 || o.Samples != 1 {
		t.Errorf("w2 overall = %+v", o)
	}
}

func TestAggregateGPUWindowWithoutDataIsEmptyNotNil(t *testing.T) {
	got := aggregateGPUWindow([]string{"w1"}, nil, 30)
	if got == nil || len(got) != 0 {
		t.Errorf("workloads = %#v, want an empty slice", got)
	}
}

// windowVM answers a range query naming the uid answered, between two others, with one series on
// node-a, and records each query with its range.
type windowVM struct {
	mu       sync.Mutex
	queries  []string
	starts   []string
	ends     []string
	steps    []string
	answered string
}

func (f *windowVM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	f.queries = append(f.queries, r.Form.Get("query"))
	f.starts = append(f.starts, r.Form.Get("start"))
	f.ends = append(f.ends, r.Form.Get("end"))
	f.steps = append(f.steps, r.Form.Get("step"))
	f.mu.Unlock()
	result := ""
	if strings.Contains(r.Form.Get("query"), "|"+f.answered+"|") {
		result = `{"metric":{"node":"node-a","workload_uid":"` + f.answered + `"},"values":[[1767225600,"40"],[1767225660,"60"],[1767225720,"NaN"]]}`
	}
	_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[` + result + `]}}`))
}

func TestGPUUtilizationWindowQueriesInBatches(t *testing.T) {
	vm := &windowVM{answered: "wl-7"}
	a := newTestAPI(t, testConfig(), Stores{VM: newVM(fakeStore(t, vm.ServeHTTP))})

	uids := make([]string, 120)
	for i := range uids {
		uids[i] = fmt.Sprintf("wl-%d", i)
	}
	now := time.Unix(1767225690, 0)
	resp, err := a.gpuUtilizationWindow(context.Background(), gpuWindowQuery{uids: uids, window: 30 * time.Minute, step: time.Minute}, now)
	if err != nil {
		t.Fatal(err)
	}

	if len(vm.queries) != 3 {
		t.Fatalf("queries = %d, want 3 batches of at most %d uids", len(vm.queries), gpuWindowUIDBatch)
	}
	if q := vm.queries[0]; !strings.HasPrefix(q, `avg by (node, workload_uid) (max by (node, gpu_id, workload_uid) (gpu_busy{workload_uid=~"wl-0|wl-1|`) || !strings.HasSuffix(q, `"}))`) {
		t.Errorf("query = %s, want one value per GPU averaged per node", q)
	}
	for i := range vm.starts {
		start, _ := strconv.ParseInt(vm.starts[i], 10, 64)
		end, _ := strconv.ParseInt(vm.ends[i], 10, 64)
		if end != 1767225660 {
			t.Errorf("end = %d, want now rounded down to the step, 1767225660", end)
		}
		if end-start != 29*60 {
			t.Errorf("range = %ds, want 29m so 30 points fit", end-start)
		}
		if vm.steps[i] != "60" {
			t.Errorf("step = %s, want 60", vm.steps[i])
		}
	}

	want := []GPUWindowWorkload{{
		UID:     "wl-7",
		Overall: GPUWindowOverall{Max: 60, Avg: 50, Samples: 2, ExpectedSamples: 30},
		Nodes:   []GPUWindowNode{{Node: "node-a", Max: 60, Samples: 2}},
	}}
	if !reflect.DeepEqual(resp.Workloads, want) {
		t.Errorf("workloads = %+v, want %+v", resp.Workloads, want)
	}
}

func TestHandleGPUWindowRejectsBadRequests(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, body := range []string{
		`not json`,
		`{"workload_uids":[],"window":"30m","step":"1m"}`,
		`{"workload_uids":["a"],"window":"30m","step":"7m"}`,
	} {
		rec := send(t, a, http.MethodPost, "/dataplane/v1/workloads/gpu-utilization/window", CallerSaFEJobManager, body)
		wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	}
}

func TestHandleGPUWindowRejectsLargeBodies(t *testing.T) {
	cfg := testConfig()
	cfg.MaxBodyBytes = 64
	a := newTestAPI(t, cfg, Stores{})
	body := `{"workload_uids":["` + strings.Repeat("a", 100) + `"],"window":"30m","step":"1m"}`
	rec := send(t, a, http.MethodPost, "/dataplane/v1/workloads/gpu-utilization/window", CallerSaFEJobManager, body)
	e := wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	if !strings.Contains(e["message"].(string), "larger than 64 bytes") {
		t.Errorf("message = %v", e["message"])
	}
}

func TestHandleGPUWindowStoreFailures(t *testing.T) {
	body := `{"workload_uids":["a"],"window":"30m","step":"1m"}`
	down := fakeStore(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "vmstorage unavailable", http.StatusServiceUnavailable)
	})
	rec := send(t, newTestAPI(t, testConfig(), Stores{VM: newVM(down)}), http.MethodPost,
		"/dataplane/v1/workloads/gpu-utilization/window", CallerSaFEJobManager, body)
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, "victoriametrics")

	release := make(chan struct{})
	slow := fakeStore(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	vm := store.NewVictoriaMetrics(store.VMConfig{URL: slow, Timeout: 50 * time.Millisecond})
	rec = send(t, newTestAPI(t, testConfig(), Stores{VM: vm}), http.MethodPost,
		"/dataplane/v1/workloads/gpu-utilization/window", CallerSaFEJobManager, body)
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreTimeout, "victoriametrics")
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// DefaultGPUWindowMetric is the per-GPU utilization series telemetry-gateway attributes to workloads.
const DefaultGPUWindowMetric = "workload_amd_gpu_gfx_activity"

var metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

// ValidMetricName reports whether s can be the window metric.
func ValidMetricName(s string) bool { return metricNameRE.MatchString(s) }

// GPUWindowRequest is the request of POST /workloads/gpu-utilization/window, as robust-api takes it.
type GPUWindowRequest struct {
	WorkloadUIDs []string `json:"workload_uids"`
	Window       string   `json:"window"`
	Step         string   `json:"step"`
}

// GPUWindowOverall is the per-step average utilization across a workload's nodes.
type GPUWindowOverall struct {
	Max             float64 `json:"max"`
	Avg             float64 `json:"avg"`
	Samples         int     `json:"samples"`
	ExpectedSamples int     `json:"expected_samples"`
}

// GPUWindowNode is one node's peak utilization over the window.
type GPUWindowNode struct {
	Node    string  `json:"node"`
	Max     float64 `json:"max"`
	Samples int     `json:"samples"`
}

// GPUWindowWorkload is one workload of the window answer.
type GPUWindowWorkload struct {
	UID     string           `json:"uid"`
	Overall GPUWindowOverall `json:"overall"`
	Nodes   []GPUWindowNode  `json:"nodes"`
}

// GPUWindowResponse is the object robust-api answered under "data", plus server_time.
type GPUWindowResponse struct {
	Workloads []GPUWindowWorkload `json:"workloads"`
	Meta
}

const (
	gpuWindowMaxUIDs  = 200
	gpuWindowMinSpan  = 5 * time.Minute
	gpuWindowMaxSpan  = 24 * time.Hour
	gpuWindowMinStep  = 30 * time.Second
	gpuWindowMaxStep  = 10 * time.Minute
	gpuWindowUIDBatch = 50
)

// gpuWindowQuery is a validated window request.
type gpuWindowQuery struct {
	uids   []string
	window time.Duration
	step   time.Duration
}

func (q gpuWindowQuery) expectedSamples() int { return int(q.window / q.step) }

func parseGPUWindowRequest(req *GPUWindowRequest) (gpuWindowQuery, error) {
	var q gpuWindowQuery
	seen := map[string]bool{}
	for _, uid := range req.WorkloadUIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			return q, fmt.Errorf("workload_uids has an empty uid")
		}
		if !seen[uid] {
			seen[uid] = true
			q.uids = append(q.uids, uid)
		}
	}
	switch {
	case len(q.uids) == 0:
		return q, fmt.Errorf("workload_uids is empty")
	case len(q.uids) > gpuWindowMaxUIDs:
		return q, fmt.Errorf("workload_uids has %d uids, at most %d are allowed", len(q.uids), gpuWindowMaxUIDs)
	}

	var err error
	if q.window, err = ParseDuration(req.Window); err != nil {
		return q, fmt.Errorf("window: %w", err)
	}
	if q.window < gpuWindowMinSpan || q.window > gpuWindowMaxSpan {
		return q, fmt.Errorf("window %q is outside [%s, %s]", req.Window, gpuWindowMinSpan, gpuWindowMaxSpan)
	}
	if q.step, err = ParseDuration(req.Step); err != nil {
		return q, fmt.Errorf("step: %w", err)
	}
	if q.step < gpuWindowMinStep || q.step > gpuWindowMaxStep {
		return q, fmt.Errorf("step %q is outside [%s, %s]", req.Step, gpuWindowMinStep, gpuWindowMaxStep)
	}
	if q.window%q.step != 0 {
		return q, fmt.Errorf("window %q is not a whole multiple of step %q", req.Window, req.Step)
	}
	return q, nil
}

func (a *API) handleGPUWindow(w http.ResponseWriter, r *http.Request) {
	var req GPUWindowRequest
	if err := a.decodeBody(w, r, &req); err != nil {
		a.writeError(w, r, err)
		return
	}
	q, err := parseGPUWindowRequest(&req)
	if err != nil {
		a.writeError(w, r, invalidArgument("%v", err))
		return
	}
	resp, err := a.gpuUtilizationWindow(r.Context(), q, a.now())
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// gpuUtilizationWindow reads the window ending at now, rounded down to the step so that every
// batch, and every repeat of the request within one step, sees the same evaluation timestamps.
// The range starts one step after now-window, so a fully covered window has exactly
// expectedSamples points.
func (a *API) gpuUtilizationWindow(ctx context.Context, q gpuWindowQuery, now time.Time) (*GPUWindowResponse, error) {
	end := now.Truncate(q.step)
	start := end.Add(-q.window + q.step)
	metric := a.cfg.GPUWindowMetric

	var series []store.Series
	for first := 0; first < len(q.uids); first += gpuWindowUIDBatch {
		batch := q.uids[first:min(first+gpuWindowUIDBatch, len(q.uids))]
		quoted := make([]string, len(batch))
		for i, uid := range batch {
			quoted[i] = regexp.QuoteMeta(uid)
		}
		// A GPU's series restarts whenever a per-process label such as kfd_process_id changes,
		// and the old series stays in the lookback, so collapse to one value per GPU before
		// averaging the node.
		query := fmt.Sprintf(`avg by (node, workload_uid) (max by (node, gpu_id, workload_uid) (%s{workload_uid=~%s}))`,
			metric, strconv.Quote(strings.Join(quoted, "|")))
		got, err := a.stores.VM.RangeSeries(ctx, query, start, end, stepSeconds(q.step))
		if err != nil {
			return nil, err
		}
		series = append(series, got...)
	}
	return &GPUWindowResponse{Workloads: aggregateGPUWindow(q.uids, series, q.expectedSamples())}, nil
}

func stepSeconds(step time.Duration) int {
	s := int((step + time.Second - 1) / time.Second)
	return max(s, 1)
}

// aggregateGPUWindow turns per-(node, workload) average series into the response, in the order
// of uids. The overall series is, at each timestamp, the mean of the nodes reporting then: nodes
// weigh equally whatever their GPU count. Workloads and nodes without a point are left out.
func aggregateGPUWindow(uids []string, series []store.Series, expected int) []GPUWindowWorkload {
	type nodeStats struct {
		max     float64
		samples int
	}
	type tick struct {
		sum   float64
		nodes int
	}
	type acc struct {
		nodes map[string]*nodeStats
		ticks map[int64]*tick
	}
	by := map[string]*acc{}
	for _, s := range series {
		uid, node := s.Labels["workload_uid"], s.Labels["node"]
		if uid == "" || node == "" || len(s.Points) == 0 {
			continue
		}
		w := by[uid]
		if w == nil {
			w = &acc{nodes: map[string]*nodeStats{}, ticks: map[int64]*tick{}}
			by[uid] = w
		}
		n := w.nodes[node]
		if n == nil {
			n = &nodeStats{}
			w.nodes[node] = n
		}
		for _, p := range s.Points {
			if n.samples == 0 || p.Value > n.max {
				n.max = p.Value
			}
			n.samples++
			t := w.ticks[p.Time.UnixMilli()]
			if t == nil {
				t = &tick{}
				w.ticks[p.Time.UnixMilli()] = t
			}
			t.sum += p.Value
			t.nodes++
		}
	}

	out := []GPUWindowWorkload{}
	for _, uid := range uids {
		w := by[uid]
		if w == nil || len(w.ticks) == 0 {
			continue
		}
		overall := GPUWindowOverall{ExpectedSamples: expected}
		var total float64
		for _, t := range w.ticks {
			v := t.sum / float64(t.nodes)
			if overall.Samples == 0 || v > overall.Max {
				overall.Max = v
			}
			total += v
			overall.Samples++
		}
		overall.Avg = total / float64(overall.Samples)

		nodes := make([]GPUWindowNode, 0, len(w.nodes))
		for name, n := range w.nodes {
			nodes = append(nodes, GPUWindowNode{Node: name, Max: n.max, Samples: n.samples})
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Node < nodes[j].Node })
		out = append(out, GPUWindowWorkload{UID: uid, Overall: overall, Nodes: nodes})
	}
	return out
}

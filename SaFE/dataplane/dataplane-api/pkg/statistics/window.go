/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"sort"
	"time"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

const (
	currentSpan = 15 * time.Minute
	avg3hSpan   = 3 * time.Hour
)

// nodeSeries is one node's series of a subject: at each step, the mean of the node's GPUs.
type nodeSeries struct {
	node   string
	points []vmclient.DataPoint
}

// readRange is the range every window of a round is cut from: the steps of the longest span
// ending at end, end itself included. end is a whole number of steps, so every window and every
// repeat of a round within one step sees the same timestamps, and a fully covered window of
// length w has exactly w/step points.
type readRange struct {
	end  time.Time
	step time.Duration
	span time.Duration
}

func newReadRange(now time.Time, step time.Duration, spans ...time.Duration) readRange {
	r := readRange{end: now.Truncate(step), step: step}
	for _, s := range spans {
		r.span = max(r.span, s)
	}
	return r
}

func (r readRange) start() time.Time { return r.end.Add(-r.span + r.step) }

// within reports whether t falls in the trailing window of length w: after end-w, up to end.
func (r readRange) within(t time.Time, w time.Duration) bool {
	return t.After(r.end.Add(-w)) && !t.After(r.end)
}

// windowStats is a subject's utilization over the trailing window of length w, defined as
// robust-api's window endpoint did. The overall series is, at each step, the mean of the nodes
// reporting then, so nodes weigh equally whatever their GPU count; max, avg and samples are over
// the steps with a value. Each node keeps its own peak and the steps it reported in. ok is false
// when no node has a point in the window.
func windowStats(nodes []nodeSeries, r readRange, w time.Duration) (amdv1.GPUUtilizationWindow, bool) {
	type tick struct {
		sum   float64
		nodes int
	}
	out := amdv1.GPUUtilizationWindow{
		Window:          amdv1.FormatGPUUtilizationWindow(w),
		ExpectedSamples: int(w / r.step),
	}
	ticks := map[int64]*tick{}
	for _, n := range nodes {
		if n.node == "" {
			continue
		}
		var peak amdv1.GPUUtilizationNode
		for _, p := range n.points {
			if !r.within(p.Timestamp, w) {
				continue
			}
			if peak.Samples == 0 || p.Value > peak.Max {
				peak.Max = p.Value
			}
			peak.Samples++
			t := ticks[p.Timestamp.UnixMilli()]
			if t == nil {
				t = &tick{}
				ticks[p.Timestamp.UnixMilli()] = t
			}
			t.sum += p.Value
			t.nodes++
		}
		if peak.Samples > 0 {
			peak.Node = n.node
			out.Nodes = append(out.Nodes, peak)
		}
	}
	if len(ticks) == 0 {
		return out, false
	}
	var total float64
	for _, t := range ticks {
		v := t.sum / float64(t.nodes)
		if out.Samples == 0 || v > out.Max {
			out.Max = v
		}
		total += v
		out.Samples++
	}
	out.Avg = total / float64(out.Samples)
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].Node < out.Nodes[j].Node })
	return out, true
}

// average is the mean of the overall series over the trailing window of length w, nil without a
// point.
func average(nodes []nodeSeries, r readRange, w time.Duration) *float64 {
	stats, ok := windowStats(nodes, r, w)
	if !ok {
		return nil
	}
	return &stats.Avg
}

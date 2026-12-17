/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"math"
	"reflect"
	"testing"
	"time"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// series is a node's series, one value a minute from t0; NaN leaves a gap.
func series(node string, t0 time.Time, values ...float64) nodeSeries {
	s := nodeSeries{node: node}
	for i, v := range values {
		if !math.IsNaN(v) {
			s.points = append(s.points, vmclient.DataPoint{Timestamp: t0.Add(time.Duration(i) * time.Minute), Value: v})
		}
	}
	return s
}

var gap = math.NaN()

func TestReadRangeEndsOnAStepAndHoldsTheLongestSpan(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 30, 0, time.UTC)
	r := newReadRange(now, time.Minute, 5*time.Minute, 3*time.Hour, 30*time.Minute)
	if want := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC); !r.end.Equal(want) {
		t.Errorf("end = %v, want now rounded down to the step", r.end)
	}
	if got := r.end.Sub(r.start()); got != 3*time.Hour-time.Minute {
		t.Errorf("range = %v, want 2h59m so 180 points fit", got)
	}
	if !r.within(r.end, 5*time.Minute) || !r.within(r.end.Add(-4*time.Minute), 5*time.Minute) || r.within(r.end.Add(-5*time.Minute), 5*time.Minute) {
		t.Error("a 5m window holds the 5 steps up to end and nothing before")
	}
}

// The fixture of robust-api's window test: per timestamp the node mean is 20, 30 and 60.
func TestWindowStatsMatchesTheWindowEndpoint(t *testing.T) {
	end := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	t0 := end.Add(-2 * time.Minute)
	r := readRange{end: end, step: time.Minute, span: 30 * time.Minute}
	got, ok := windowStats([]nodeSeries{
		series("n2", t0, 30, gap, 70),
		series("n1", t0, 10, 30, 50),
	}, r, 30*time.Minute)
	if !ok {
		t.Fatal("no stats")
	}
	if got.Window != "30m" || got.Max != 60 || got.Samples != 3 || got.ExpectedSamples != 30 || math.Abs(got.Avg-110.0/3) > 1e-9 {
		t.Errorf("window = %+v", got)
	}
	want := []amdv1.GPUUtilizationNode{{Node: "n1", Max: 50, Samples: 3}, {Node: "n2", Max: 70, Samples: 2}}
	if !reflect.DeepEqual(got.Nodes, want) {
		t.Errorf("nodes = %+v, want %+v", got.Nodes, want)
	}
}

func TestWindowStatsKeepsAMeasuredZero(t *testing.T) {
	end := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	r := readRange{end: end, step: time.Minute, span: time.Hour}
	got, ok := windowStats([]nodeSeries{series("n1", end.Add(-2*time.Minute), gap, 0, gap)}, r, time.Hour)
	if !ok || got.Max != 0 || got.Avg != 0 || got.Samples != 1 || got.ExpectedSamples != 60 {
		t.Errorf("window = %+v, ok %v; an idle workload reports the zero it measured", got, ok)
	}
}

// Every window is cut from the same range: a shorter window is the tail of a longer one.
func TestWindowStatsCutsEachWindowFromTheSameRange(t *testing.T) {
	end := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	r := newReadRange(end.Add(10*time.Second), time.Minute, 10*time.Minute)
	// Ten points: 90 for the first five minutes, then 10.
	nodes := []nodeSeries{series("n1", end.Add(-9*time.Minute), 90, 90, 90, 90, 90, 10, 10, 10, 10, 10)}

	long, _ := windowStats(nodes, r, 10*time.Minute)
	short, _ := windowStats(nodes, r, 5*time.Minute)
	if long.Samples != 10 || long.Max != 90 || long.Avg != 50 || long.ExpectedSamples != 10 {
		t.Errorf("10m = %+v", long)
	}
	if short.Samples != 5 || short.Max != 10 || short.Avg != 10 || short.ExpectedSamples != 5 {
		t.Errorf("5m = %+v, want only the last five points", short)
	}
	if got := average(nodes, r, 2*time.Minute); got == nil || *got != 10 {
		t.Errorf("2m average = %v", got)
	}
	// A point after end, from a scrape that landed late, is in no window.
	late := append(nodes, series("n2", end.Add(time.Minute), 100))
	if got, _ := windowStats(late, r, 10*time.Minute); got.Max != 90 || len(got.Nodes) != 1 {
		t.Errorf("window with a point after end = %+v", got)
	}
}

func TestWindowStatsWithoutPointsIsUncovered(t *testing.T) {
	r := readRange{end: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), step: time.Minute, span: time.Hour}
	got, ok := windowStats(nil, r, 30*time.Minute)
	if ok || got.Samples != 0 || got.ExpectedSamples != 30 || got.Window != "30m" || got.Nodes != nil {
		t.Errorf("window = %+v, ok %v", got, ok)
	}
	if average(nil, r, time.Hour) != nil {
		t.Error("an average of nothing is not nil")
	}
	// Points older than the window are not in it.
	old := []nodeSeries{series("n1", r.end.Add(-2*time.Hour), 50)}
	if _, ok := windowStats(old, r, time.Hour); ok {
		t.Error("a point older than the window counted")
	}
}

func TestFormatWindow(t *testing.T) {
	for d, want := range map[time.Duration]string{
		5 * time.Minute: "5m", 3 * time.Hour: "3h", 90 * time.Minute: "90m", 24 * time.Hour: "24h", 30 * time.Second: "30s",
	} {
		if got := amdv1.FormatGPUUtilizationWindow(d); got != want {
			t.Errorf("%v = %q, want %q", d, got, want)
		}
	}
}

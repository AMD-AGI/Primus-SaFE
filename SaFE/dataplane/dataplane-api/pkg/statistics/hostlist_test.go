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
)

func TestSplitNodesExpandsSlurmHostlists(t *testing.T) {
	cases := map[string][]string{
		"":                       nil,
		"n1":                     {"n1"},
		"n1, n2":                 {"n1", "n2"},
		"gpu-[01-03,07],login1":  {"gpu-01", "gpu-02", "gpu-03", "gpu-07", "login1"},
		"r[1-2]-n[8-9]":          {"r1-n8", "r1-n9", "r2-n8", "r2-n9"},
		"bad[3-1]":               {"bad[3-1]"},
		"bad[x-2]":               {"bad[x-2]"},
		"open[1-2":               {"open[1-2"},
		"a[1-2],b":               {"a1", "a2", "b"},
		"stray]":                 {"stray]"},
		"gpu-[1-2],gpu-[10-11],": {"gpu-1", "gpu-2", "gpu-10", "gpu-11"},
	}
	for in, want := range cases {
		if got := splitNodes(in); !reflect.DeepEqual(got, want) {
			t.Errorf("splitNodes(%q) = %q, want %q", in, got, want)
		}
	}
	if got := splitNodes("n[1-4096]"); len(got) != 4096 {
		t.Errorf("n[1-4096] expands to %d names", len(got))
	}
	for _, in := range []string{"n[0-99999999]", "n[1-4096,5000]", "a[1-100]b[1-100]", "a[1-2]b[1-100]c[1-100]"} {
		if got := splitNodes(in); !reflect.DeepEqual(got, []string{in}) {
			t.Errorf("splitNodes(%q) = %d names, want the item kept as is", in, len(got))
		}
	}
}

func TestSpreadGPUsSplitsAJobEvenly(t *testing.T) {
	got := map[string]int{"n1": 2}
	spreadGPUs(got, []string{"n1", "n2", "n3"}, 8)
	if want := map[string]int{"n1": 5, "n2": 3, "n3": 2}; !reflect.DeepEqual(got, want) {
		t.Errorf("spread = %v, want %v", got, want)
	}
	spreadGPUs(got, nil, 8)
	spreadGPUs(got, []string{"n1"}, 0)
	if got["n1"] != 5 {
		t.Errorf("a job without nodes or GPUs changed n1 to %d", got["n1"])
	}
}

func TestUsageOfCountsAReplacementOnce(t *testing.T) {
	at := func(m int) time.Time { return hour0.Add(time.Duration(m) * time.Minute) }
	cases := []struct {
		name      string
		intervals []heldInterval
		want      gpuUse
	}{
		{name: "nothing", want: gpuUse{}},
		{name: "a replacement after its instance",
			intervals: []heldInterval{{8, at(0), at(20)}, {8, at(20), at(60)}},
			want:      gpuUse{peak: 8, hours: 8}},
		{name: "two workers at once",
			intervals: []heldInterval{{4, at(0), at(60)}, {4, at(30), at(60)}},
			want:      gpuUse{peak: 8, hours: 6}},
		{name: "no GPUs or no time",
			intervals: []heldInterval{{0, at(0), at(60)}, {8, at(30), at(30)}},
			want:      gpuUse{}},
	}
	for _, c := range cases {
		if got := usageOf(c.intervals); got.peak != c.want.peak || math.Abs(got.hours-c.want.hours) > 1e-9 {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestWeightedStatsWeighsPartialHours(t *testing.T) {
	hours := []hourValue{
		{hour: hour0.Add(-2 * time.Hour), avg: 99}, // before the run
		{hour: hour0.Add(-time.Hour), avg: 10},
		{hour: hour0, avg: 90},
	}
	got := weightedStats(hours, hour0.Add(-time.Hour), hour0.Add(30*time.Minute))
	if got == nil || math.Abs(got.avg-(10*60+90*30)/90.0) > 1e-9 {
		t.Fatalf("stats = %+v, want the average weighted by the run in each hour", got)
	}
	if got.p50 != 10 || got.p95 != 90 {
		t.Errorf("percentiles = %+v, want those of the two hours of the run", got)
	}
	if weightedStats(hours[:1], hour0, hour0.Add(time.Hour)) != nil {
		t.Error("no hour of the run, but statistics")
	}
}

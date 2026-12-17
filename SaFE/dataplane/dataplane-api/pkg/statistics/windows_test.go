/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseWindowsTakesTheUnionOfTheWriters(t *testing.T) {
	got, rejected := parseWindows(map[string]string{
		"job-manager":      "30m, 2h\n1h",
		"resource-manager": `["5m", "60m"]`,
		"other":            "1d;2h",
	}, time.Minute)
	want := []time.Duration{5 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 24 * time.Hour}
	if !reflect.DeepEqual(got, want) || len(rejected) != 0 {
		t.Errorf("windows = %v, rejected %v; want %v", got, rejected, want)
	}
}

func TestParseWindowsLeavesOutWhatItCannotCompute(t *testing.T) {
	got, rejected := parseWindows(map[string]string{
		"a": "half an hour, 25h, 0s, -5m, 90s, 15m",
	}, time.Minute)
	if want := []time.Duration{15 * time.Minute}; !reflect.DeepEqual(got, want) {
		t.Errorf("windows = %v, want %v", got, want)
	}
	if len(rejected) != 5 {
		t.Fatalf("rejected = %v, want 5 entries", rejected)
	}
	for _, want := range []string{`"half an hour"`, `"25h" is outside`, `"0s" is outside`, `"-5m" is outside`, `"90s" is not a whole number`} {
		if !strings.Contains(strings.Join(rejected, "\n"), want) {
			t.Errorf("rejected = %v, want one with %s", rejected, want)
		}
	}
}

func TestParseWindowsKeepsTheShortestEight(t *testing.T) {
	got, rejected := parseWindows(map[string]string{
		"a": "1m,2m,3m,4m,5m",
		"b": "6m,7m,8m,9m,10m",
	}, time.Minute)
	if len(got) != maxWindows || got[0] != time.Minute || got[7] != 8*time.Minute {
		t.Errorf("windows = %v", got)
	}
	if len(rejected) != 2 || !strings.Contains(rejected[0], "9m0s is past the first 8") {
		t.Errorf("rejected = %v", rejected)
	}
}

func TestParseWindowsOfNothing(t *testing.T) {
	for _, data := range []map[string]string{nil, {}, {"a": ""}, {"a": " , "}} {
		if got, rejected := parseWindows(data, time.Minute); len(got) != 0 || len(rejected) != 0 {
			t.Errorf("%v: windows %v, rejected %v", data, got, rejected)
		}
	}
}

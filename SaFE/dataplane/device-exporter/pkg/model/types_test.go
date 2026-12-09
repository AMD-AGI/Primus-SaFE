/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model

import "testing"

func TestParseUverbsIndex(t *testing.T) {
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{"/dev/infiniband/uverbs3", "3", true},
		{"/dev/infiniband/uverbs0", "0", true},
		{"/dev/dri/card1", "", false},
		{"/dev/infiniband/uverbs", "", false},
		{"/dev/infiniband/rdma_cm", "", false},
	}
	for _, c := range cases {
		got, ok := ParseUverbsIndex(c.path)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseUverbsIndex(%q) = (%q,%v), want (%q,%v)", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestValueWithUnitMegaBytes(t *testing.T) {
	cases := []struct {
		v    ValueWithUnit
		want int64
	}{
		{ValueWithUnit{Value: 192, Unit: "GB"}, 192 * 1024},
		{ValueWithUnit{Value: 2048, Unit: "MB"}, 2048},
		{ValueWithUnit{Value: 1, Unit: "TB"}, 1 << 20},
		{ValueWithUnit{Value: 100, Unit: "N/A"}, 0},
	}
	for _, c := range cases {
		if got := c.v.MegaBytes(); got != c.want {
			t.Errorf("MegaBytes(%v) = %d, want %d", c.v, got, c.want)
		}
	}
}

func TestExtractJSON(t *testing.T) {
	raw := "warn: foo\n[{\"gpu\":0}]\ntrailing"
	if got := ExtractJSON(raw); got != `[{"gpu":0}]` {
		t.Errorf("ExtractJSON = %q", got)
	}
	for _, raw := range []string{"[WARNING] Some GPUs are in a low power state\n[AMDSMI] init\n  [{\"gpu\":0}]\nbye [x]", "[{\"gpu\":0}]"} {
		if got := ExtractJSON(raw); got != `[{"gpu":0}]` {
			t.Errorf("ExtractJSON(%q) = %q", raw, got)
		}
	}
	if got := ExtractJSON("[WARNING] only a log line\n"); got != "" {
		t.Errorf("ExtractJSON(log only) = %q, want empty", got)
	}
	if got := ExtractJSON("no array here"); got != "" {
		t.Errorf("ExtractJSON(no array) = %q, want empty", got)
	}
}

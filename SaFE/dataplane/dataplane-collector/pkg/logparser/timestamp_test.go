/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logparser

import (
	"testing"
	"time"
)

func TestExtractTimestampPlacesAYearlessLineAndTellsAZone(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 5, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Time
		zoned bool
	}{
		{"1765260000", time.Unix(1765260000, 0), true},
		{"2026-12-09T06:00:00+08:00", time.Date(2026, 12, 9, 6, 0, 0, 0, time.FixedZone("", 8*3600)), true},
		{"2026-12-09 06:00:00", time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC), false},
		// A line of December 31 read on January 1 stays in December.
		{"Dec 31 23:59:00", time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC), false},
		{"01/01 00:04:00", time.Date(2027, 1, 1, 0, 4, 0, 0, time.UTC), false},
		{"not a time", time.Time{}, false},
	} {
		got, zoned := extractTimestamp(map[string]string{"timestamp": tc.value}, now)
		if !got.Equal(tc.want) || zoned != tc.zoned {
			t.Errorf("%q: %v (zoned %v), want %v (zoned %v)", tc.value, got, zoned, tc.want, tc.zoned)
		}
	}
	if got, _ := extractTimestamp(map[string]string{}, now); !got.IsZero() {
		t.Errorf("no group: %v", got)
	}
}

// A line's own time wins when it carries a zone; otherwise the time telemetry-gateway sent; otherwise the
// zone-less time as UTC; otherwise now, as not known.
func TestLineTimePrefersAnAbsoluteTime(t *testing.T) {
	now := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
	sent := float64(time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC).Unix())
	zoned := map[string]string{"timestamp": "2026-12-15T04:00:00Z"}
	local := map[string]string{"timestamp": "2026-12-15 12:00:00"}
	for _, tc := range []struct {
		groups map[string]string
		sent   float64
		want   time.Time
		known  bool
	}{
		{zoned, sent, time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC), true},
		{local, sent, time.Unix(int64(sent), 0), true},
		{local, 0, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC), true},
		{nil, 0, now, false},
	} {
		got, known := lineTimeKnown(tc.groups, tc.sent, now)
		if !got.Equal(tc.want) || known != tc.known {
			t.Errorf("%v sent %v: %v (known %v), want %v (known %v)", tc.groups, tc.sent, got, known, tc.want, tc.known)
		}
	}
	if got := lineTime(nil, sent, now); !got.Equal(time.Unix(int64(sent), 0)) {
		t.Errorf("lineTime %v", got)
	}
}

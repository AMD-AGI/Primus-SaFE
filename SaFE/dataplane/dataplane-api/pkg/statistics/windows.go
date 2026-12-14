/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// maxWindows and maxWindowSpan bound what the ConfigMap may ask for.
	maxWindows    = 8
	maxWindowSpan = 24 * time.Hour
)

// defaultWindows are computed when the ConfigMap is missing or lists nothing usable.
var defaultWindows = []time.Duration{5 * time.Minute, 3 * time.Hour}

// parseWindows reads the windows ConfigMap: every key is one writer's list of durations, written
// as "30m,2h", separated by commas, semicolons or lines, or as a JSON array of strings. The result is the union, shortest first,
// without the entries that do not parse, are not positive, exceed 24h or are not a whole number of
// steps, and without those past the first eight; rejected says what was left out and why.
func parseWindows(data map[string]string, step time.Duration) (windows []time.Duration, rejected []string) {
	seen := map[time.Duration]bool{}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		for _, entry := range splitWindows(data[key]) {
			d, err := parseDuration(entry)
			switch {
			case err != nil:
				rejected = append(rejected, fmt.Sprintf("%s: %q: %v", key, entry, err))
			case d <= 0 || d > maxWindowSpan:
				rejected = append(rejected, fmt.Sprintf("%s: %q is outside (0, %s]", key, entry, maxWindowSpan))
			case d%step != 0:
				rejected = append(rejected, fmt.Sprintf("%s: %q is not a whole number of %s steps", key, entry, step))
			case !seen[d]:
				seen[d] = true
				windows = append(windows, d)
			}
		}
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i] < windows[j] })
	if len(windows) > maxWindows {
		for _, d := range windows[maxWindows:] {
			rejected = append(rejected, fmt.Sprintf("%s is past the first %d windows", d, maxWindows))
		}
		windows = windows[:maxWindows]
	}
	return windows, rejected
}

func splitWindows(value string) []string {
	value = strings.TrimSpace(value)
	var list []string
	if !strings.HasPrefix(value, "[") || json.Unmarshal([]byte(value), &list) != nil {
		list = strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' })
	}
	out := list[:0]
	for _, entry := range list {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// parseDuration reads a duration as Go writes one ("1h30m") or with a day suffix ("1d").
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if days, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscanf(days, "%d", &n); err == nil && fmt.Sprint(n) == days {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	return time.ParseDuration(s)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"database/sql"
	"testing"
	"time"
)

func TestFillStatusFieldsOfWhatCannotBeRead(t *testing.T) {
	created := sql.NullTime{Time: time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC), Valid: true}

	var in Instance
	in.fillStatusFields([]byte(`not json`), []byte(`not json`), created, "", `not json`)
	if in.Reason != "" || in.PendingSeconds != nil || in.Scheduled != nil || in.Waiting != nil {
		t.Errorf("unreadable records gave %+v", in)
	}

	// A container start the kubelet stamped before the control plane created the pod is not a
	// negative wait.
	in = Instance{}
	in.fillStatusFields([]byte(`{"first_running_at":"2026-12-12T02:59:59Z"}`), nil, created, "", "")
	if in.PendingSeconds == nil || *in.PendingSeconds != 0 {
		t.Errorf("pending = %v, want 0", in.PendingSeconds)
	}

	// Without a creation time there is no wait.
	in = Instance{}
	in.fillStatusFields([]byte(`{"first_running_at":"2026-12-12T03:01:00Z"}`), nil, sql.NullTime{}, "", "")
	if in.PendingSeconds != nil {
		t.Errorf("pending without a creation = %v", *in.PendingSeconds)
	}

	// The earliest start of the containers, current or previous, when pod_status has none.
	in = Instance{}
	in.fillStatusFields(nil, []byte(`[{"current":{"started_at":"2026-12-12T03:05:00Z"},"last_termination":{"started_at":"2026-12-12T03:02:00Z"}},`+
		`{"current":{"started_at":"2026-12-12T03:03:00Z"}},{"name":"never-started"}]`), created, "", "")
	if in.PendingSeconds == nil || *in.PendingSeconds != 120 {
		t.Errorf("pending = %v, want 120", in.PendingSeconds)
	}
}

// The image pulls end at the first start of the container that started last, each container's
// first start read as far as the records hold it.
func TestPullBound(t *testing.T) {
	at := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, "2026-12-12T"+s+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	podFirst := at("03:00:10")
	for _, c := range []struct {
		name       string
		containers string
		want       *time.Time
	}{
		{"not recorded", ``, podFirst},
		{"unreadable", `not json`, podFirst},
		{"no containers", `[]`, podFirst},
		{"a sidecar, then the main container", `[{"restart_count":0,"current":{"started_at":"2026-12-12T03:00:10Z"}},` +
			`{"restart_count":0,"current":{"started_at":"2026-12-12T03:25:05Z"}}]`, at("03:25:05")},
		{"a container not started yet", `[{"restart_count":0,"current":{"started_at":"2026-12-12T03:00:10Z"}},{"restart_count":0}]`, nil},
		{"one restart: the previous run", `[{"restart_count":1,"current":{"started_at":"2026-12-12T04:00:00Z"},` +
			`"last_termination":{"started_at":"2026-12-12T03:02:00Z"}}]`, at("03:02:00")},
		{"more restarts: the pod's first start", `[{"restart_count":5,"current":{"started_at":"2026-12-12T08:59:00Z"},` +
			`"last_termination":{"started_at":"2026-12-12T08:54:00Z"}}]`, podFirst},
		// Waiting between runs, the run that just ended is the previous one.
		{"waiting after its first run", `[{"restart_count":0,"current":{"state":"waiting"},` +
			`"last_termination":{"started_at":"2026-12-12T03:01:00Z"}}]`, at("03:01:00")},
		{"waiting after its second run: the pod's first start", `[{"restart_count":1,"current":{"state":"waiting"},` +
			`"last_termination":{"started_at":"2026-12-12T03:05:00Z"}}]`, podFirst},
		{"waiting after more runs: the pod's first start", `[{"restart_count":2,"current":{"state":"waiting"},` +
			`"last_termination":{"started_at":"2026-12-12T03:09:00Z"}}]`, podFirst},
	} {
		got := pullBound([]byte(c.containers), podFirst)
		if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// Without the pod's first start, a container that restarted more often gives what it still holds.
	if got := pullBound([]byte(`[{"restart_count":3,"current":{"started_at":"2026-12-12T05:00:00Z"},`+
		`"last_termination":{"started_at":"2026-12-12T04:00:00Z"}}]`), nil); got == nil || !got.Equal(*at("04:00:00")) {
		t.Errorf("without the pod's first start: %v", got)
	}
	if got := pullBound([]byte(`[{"restart_count":3,"current":{"started_at":"2026-12-12T05:00:00Z"}}]`), nil); got == nil || !got.Equal(*at("05:00:00")) {
		t.Errorf("only a current run: %v", got)
	}
}

// The reason is the pod's own where one is stored; Robust's fail_reason stands in only for a pod
// telemetry-gateway never saw, and never as Deleted.
func TestInstanceReasonFallsBackToRobusts(t *testing.T) {
	for _, tc := range []struct {
		name, podStatus, containers, failReason, failDetail, want string
	}{
		{"a container's reason", "", "", "OOMKilled", `{"container":{"reason":"OOMKilled"}}`, "OOMKilled"},
		{"without a detail", "", "", "Preempted", "", "Preempted"},
		{"a detail that cannot be read", "", "", "Error", "not json", "Error"},
		{"the pod's own reason first", "", "", "Error", `{"pod_reason":"DeadlineExceeded"}`, "DeadlineExceeded"},
		{"deleted", "", "", "Deleted", `{"deleted_at":"2026-12-12T03:00:00Z"}`, ""},
		{"none", "", "", "", "", ""},
		{"seen by telemetry-gateway", `{"reason":"Evicted"}`, `[{"name":"main"}]`, "Error", "", "Evicted"},
		{"seen without a reason", `{"scheduled":{"reason":"Scheduled"}}`, `[{"name":"main"}]`, "Unschedulable", "", ""},
		{"seen before it reported anything", "", `[{"name":"main"}]`, "Unschedulable", "", ""},
	} {
		var in Instance
		in.fillStatusFields([]byte(tc.podStatus), []byte(tc.containers), sql.NullTime{}, tc.failReason, tc.failDetail)
		if in.Reason != tc.want {
			t.Errorf("%s: reason %q, want %q", tc.name, in.Reason, tc.want)
		}
	}
}

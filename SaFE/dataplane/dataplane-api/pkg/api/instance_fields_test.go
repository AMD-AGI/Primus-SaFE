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
	in.fillStatusFields([]byte(`not json`), []byte(`not json`), created, `not json`)
	if in.Reason != "" || in.PendingSeconds != nil || in.Scheduled != nil || in.Waiting != nil {
		t.Errorf("unreadable records gave %+v", in)
	}

	// A container start the kubelet stamped before the control plane created the pod is not a
	// negative wait.
	in = Instance{}
	in.fillStatusFields([]byte(`{"first_running_at":"2026-12-12T02:59:59Z"}`), nil, created, "")
	if in.PendingSeconds == nil || *in.PendingSeconds != 0 {
		t.Errorf("pending = %v, want 0", in.PendingSeconds)
	}

	// Without a creation time there is no wait.
	in = Instance{}
	in.fillStatusFields([]byte(`{"first_running_at":"2026-12-12T03:01:00Z"}`), nil, sql.NullTime{}, "")
	if in.PendingSeconds != nil {
		t.Errorf("pending without a creation = %v", *in.PendingSeconds)
	}

	// The earliest start of the containers, current or previous, when pod_status has none.
	in = Instance{}
	in.fillStatusFields(nil, []byte(`[{"current":{"started_at":"2026-12-12T03:05:00Z"},"last_termination":{"started_at":"2026-12-12T03:02:00Z"}},`+
		`{"current":{"started_at":"2026-12-12T03:03:00Z"}},{"name":"never-started"}]`), created, "")
	if in.PendingSeconds == nil || *in.PendingSeconds != 120 {
		t.Errorf("pending = %v, want 120", in.PendingSeconds)
	}
}

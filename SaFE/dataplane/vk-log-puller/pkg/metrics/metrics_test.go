/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestHandlerServesMetrics(t *testing.T) {
	m := New(prometheus.NewRegistry())
	m.AddShipped(5)
	m.AddDropped(DropRate, 2)
	m.AddDropped(DropBadRequest, 1)
	m.SetBufferBytes(1024)
	m.SetFollowers(3)
	m.IncPushError()
	m.IncNoLog()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	out := string(body)
	for _, want := range []string{
		"vk_log_puller_lines_shipped_total 5\n",
		`vk_log_puller_lines_dropped_total{reason="rate"} 2` + "\n",
		`vk_log_puller_lines_dropped_total{reason="spool_full"} 0` + "\n",
		`vk_log_puller_lines_dropped_total{reason="bad_request"} 1` + "\n",
		"vk_log_puller_buffer_bytes 1024\n",
		"vk_log_puller_active_followers 3\n",
		"vk_log_puller_push_errors_total 1\n",
		"# HELP vk_log_puller_containers_without_log_total Container log streams stopped because the node holds no log of the container.\n",
		"vk_log_puller_containers_without_log_total 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

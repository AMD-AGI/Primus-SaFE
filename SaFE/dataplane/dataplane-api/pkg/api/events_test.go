/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var eventColumnNames = []string{"id", "event_uid", "namespace", "pod_name", "pod_uid", "container_name",
	"involved_kind", "involved_name", "involved_uid", "event_type", "reason", "message",
	"first_timestamp", "last_timestamp", "count", "source_component", "source_host"}

func TestListEventsFiltersAndPages(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	start, _ := time.Parse(time.RFC3339, "2026-12-09T00:00:00Z")
	end, _ := time.Parse(time.RFC3339, "2026-12-09T08:00:00Z")

	mock.ExpectQuery(`FROM container_event WHERE namespace = \$1 AND pod_uid = \$2 AND pod_name = \$3 AND involved_kind = \$4 AND `+
		`involved_name = \$5 AND reason = \$6 AND first_timestamp <= \$7 AND last_timestamp >= \$8 ORDER BY last_timestamp DESC, id DESC LIMIT 2$`).
		WithArgs("team-a", "p-1", "train-a-worker-0", "Pod", "train-a-worker-0", "BackOff", end, start).
		WillReturnRows(sqlmock.NewRows(eventColumnNames).
			AddRow(42, "e-1", "team-a", "train-a-worker-0", "p-1", "main", "Pod", "train-a-worker-0", "p-1", "Warning", "BackOff",
				"Back-off restarting failed container", t0, t0.Add(time.Hour), 12, "kubelet", "node-02").
			AddRow(41, "e-0", "team-a", "train-a-worker-0", "p-1", "", "Pod", "train-a-worker-0", "p-1", "Warning", "BackOff",
				"older", t0, t0, 1, "kubelet", "node-02"))

	q := url.Values{"namespace": {"team-a"}, "pod_uid": {"p-1"}, "pod_name": {"train-a-worker-0"}, "involved_kind": {"Pod"},
		"involved_name": {"train-a-worker-0"}, "reason": {"BackOff"}, "start": {"2026-12-09T00:00:00Z"},
		"end": {"2026-12-09T08:00:00Z"}, "limit": {"1"}}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/events?"+q.Encode(), CallerDebugAgent, "")
	body := decode(t, rec)
	items := body["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 1 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	jsonEqual(t, mustJSON(items[0]), map[string]any{
		"event_uid": "e-1", "namespace": "team-a", "pod_name": "train-a-worker-0", "pod_uid": "p-1", "container_name": "main",
		"involved": map[string]any{"kind": "Pod", "name": "train-a-worker-0", "uid": "p-1"},
		"type":     "Warning", "reason": "BackOff", "message": "Back-off restarting failed container",
		"first_timestamp": "2026-12-09T06:00:00.000Z", "last_timestamp": "2026-12-09T07:00:00.000Z", "count": 12,
		"source": map[string]any{"component": "kubelet", "host": "node-02"},
	})

	token := body["continue"].(string)
	mock.ExpectQuery(`WHERE \(last_timestamp < \$1 OR \(last_timestamp = \$2 AND id < \$3\)\) ORDER BY`).
		WithArgs(t0.Add(time.Hour), t0.Add(time.Hour), int64(42)).WillReturnRows(sqlmock.NewRows(eventColumnNames))
	rec = send(t, a, http.MethodGet, "/dataplane/v1/events?continue="+token, CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"items": []any{}, "continue": "", "server_time": testServerTime})
}

func TestListEventsRejectsAForeignCursor(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	token := cursor{T: testNow, ID: "u-1"}.encode()
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/events?continue="+token, CallerDebugAgent, ""),
		http.StatusBadRequest, CodeInvalidArgument, "")
}

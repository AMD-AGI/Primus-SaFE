/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"fmt"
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

// workload= takes any of the three keys, lists the events of the workload's own objects and of its
// pods in one list, and combines with the other filters and the cursor.
func TestListEventsOfAWorkload(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	resolve := `FROM workload w WHERE w\.uid = \$1 OR`
	objects := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"uid", "kind", "name", "namespace"}).
			AddRow("k-1", "PyTorchJob", "train-a", "team-a").
			AddRow("rs-1", "ReplicaSet", "train-a-launcher", "team-a").
			AddRow("s-1", "PyTorchJob", "train-a", "team-a").
			AddRow("x-1", "", "unnamed", "team-a")
	}
	for _, key := range []string{"train-a", "s-1", "k-1"} {
		mock.ExpectQuery(resolve).WithArgs(key).WillReturnRows(workloadRows(
			workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", namespace: "team-a", kind: "PyTorchJob", created: t0},
			workloadRow{id: "train-a", safeUID: "s-1", uid: "s-1", name: "train-a", namespace: "team-a", kind: "Workload", origin: originSaFE, created: t0}))
		mock.ExpectQuery(`^WITH RECURSIVE own`).WithArgs(`{"k-1","s-1"}`, "s-1", "train-a", MaxEventObjects+1).WillReturnRows(objects())
		mock.ExpectQuery(`GROUP BY wi\.instance_id`).WithArgs(`{"k-1","rs-1","s-1","x-1"}`, MaxEventPods+1).
			WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("p-2").AddRow("p-1"))
		// The two rows of one object give one tuple; a row without a kind gives none.
		mock.ExpectQuery(`FROM container_event WHERE reason = \$1 AND \(pod_uid = ANY\(\$2\) OR \(involved_kind, involved_name, namespace\) IN `+
			`\(\(\$3, \$4, \$5\), \(\$6, \$7, \$8\)\)\) AND last_timestamp >= \$9 ORDER BY last_timestamp DESC, id DESC LIMIT 2$`).
			WithArgs("BackOff", `{"p-2","p-1"}`, "PyTorchJob", "train-a", "team-a", "ReplicaSet", "train-a-launcher", "team-a", t0).
			WillReturnRows(sqlmock.NewRows(eventColumnNames).
				AddRow(42, "e-1", "team-a", "train-a-worker-0", "p-1", "main", "Pod", "train-a-worker-0", "p-1", "Warning", "BackOff",
					"Back-off restarting failed container", t0, t0.Add(time.Hour), 12, "kubelet", "node-02").
				AddRow(41, "e-0", "team-a", "train-a-launcher", "", "", "ReplicaSet", "train-a-launcher", "rs-1", "Warning", "BackOff",
					"older", t0, t0, 1, "replicaset-controller", ""))

		q := url.Values{"workload": {key}, "reason": {"BackOff"}, "start": {"2026-12-09T06:00:00Z"}, "limit": {"1"}}
		rec := send(t, a, http.MethodGet, "/dataplane/v1/events?"+q.Encode(), CallerDebugAgent, "")
		body := decode(t, rec)
		if rec.Code != http.StatusOK || len(body["items"].([]any)) != 1 || body["continue"] == "" {
			t.Fatalf("%s: status %d, body %s", key, rec.Code, rec.Body.String())
		}
		if _, ok := body["truncated"]; ok {
			t.Errorf("%s: truncated without a bound reached", key)
		}
	}
}

// A workload with more pods than MaxEventPods lists the events of the newest MaxEventPods and says
// so; one with no object or pod to match lists nothing without reading the events; an unknown key
// is 404.
func TestListEventsOfAWorkloadBounds(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	resolve := `FROM workload w WHERE w\.uid = \$1 OR`

	mock.ExpectQuery(resolve).WithArgs("big").WillReturnRows(workloadRows(workloadRow{uid: "big", name: "big", kind: "Job", created: t0}))
	mock.ExpectQuery(`^WITH RECURSIVE own`).WithArgs(`{"big"}`, "", "", MaxEventObjects+1).
		WillReturnRows(sqlmock.NewRows([]string{"uid", "kind", "name", "namespace"}).AddRow("big", "Job", "big", "ns"))
	pods := sqlmock.NewRows([]string{"instance_id"})
	for i := 0; i <= MaxEventPods; i++ {
		pods.AddRow(fmt.Sprintf("p-%d", i))
	}
	mock.ExpectQuery(`GROUP BY wi\.instance_id`).WithArgs(`{"big"}`, MaxEventPods+1).WillReturnRows(pods)
	mock.ExpectQuery(`FROM container_event WHERE \(pod_uid = ANY\(\$1\) OR`).WithArgs(sqlmock.AnyArg(), "Job", "big", "ns").
		WillReturnRows(sqlmock.NewRows(eventColumnNames))
	rec := send(t, a, http.MethodGet, "/dataplane/v1/events?workload=big", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"items": []any{}, "continue": "", "truncated": true, "server_time": testServerTime})

	mock.ExpectQuery(resolve).WithArgs("bare").WillReturnRows(workloadRows(workloadRow{uid: "bare", created: t0}))
	mock.ExpectQuery(`^WITH RECURSIVE own`).WillReturnRows(sqlmock.NewRows([]string{"uid", "kind", "name", "namespace"}).AddRow("bare", "", "", ""))
	mock.ExpectQuery(`GROUP BY wi\.instance_id`).WillReturnRows(sqlmock.NewRows([]string{"instance_id"}))
	rec = send(t, a, http.MethodGet, "/dataplane/v1/events?workload=bare", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"items": []any{}, "continue": "", "server_time": testServerTime})

	mock.ExpectQuery(resolve).WithArgs("gone").WillReturnRows(workloadRows())
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/events?workload=gone", CallerDebugAgent, ""), http.StatusNotFound, CodeNotFound, "")
}

func TestListEventsRejectsAForeignCursor(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	token := cursor{T: testNow, ID: "u-1"}.encode()
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/events?continue="+token, CallerDebugAgent, ""),
		http.StatusBadRequest, CodeInvalidArgument, "")
}

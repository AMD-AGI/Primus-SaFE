/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"database/sql/driver"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var workloadColumnNames = []string{"id", "safe_uid", "uid", "name", "namespace", "workspace", "kind", "user_name",
	"infra_type", "phase", "gpu_request", "parent_uid", "origin", "created_at", "updated_at", "end_at", "deleted_at"}

type workloadRow struct {
	id, safeUID, uid, name, namespace, workspace, kind, user, phase, origin string
	gpus                                                                    int
	created                                                                 time.Time
	finished, deleted                                                       any
}

func workloadRows(rows ...workloadRow) *sqlmock.Rows {
	r := sqlmock.NewRows(workloadColumnNames)
	for _, w := range rows {
		r.AddRow(w.id, w.safeUID, w.uid, w.name, w.namespace, w.workspace, w.kind, w.user, "kubernetes", w.phase, w.gpus, "",
			w.origin, w.created, w.created.Add(time.Minute), w.finished, w.deleted)
	}
	return r
}

func TestListWorkloadsFiltersAndPages(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t1 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 8, 9, 0, 0, 123456000, time.UTC)

	start, end := "2026-12-08T00:00:00Z", "2026-12-09T00:00:00Z"
	ts := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	filterArgs := []driver.Value{"team-a", "ws-a", "PyTorchJob", "Running", ts(end), ts(start)}
	// The phase and start filters read the derived phase and end.
	mock.ExpectQuery(`^SELECT COUNT\(\*\) FROM workload w` + regexp.QuoteMeta(derivedLateral) + ` WHERE w\.namespace = \$1 AND ` +
		regexp.QuoteMeta(exprWorkspace) + ` = \$2 AND ` + regexp.QuoteMeta(exprKind) + ` = \$3 AND ` + regexp.QuoteMeta(exprPhase) +
		` = \$4 AND w\.created_at <= \$5 AND \(` + regexp.QuoteMeta(exprFinished) + ` IS NULL OR ` +
		regexp.QuoteMeta(exprFinished) + ` >= \$6\)$`).
		WithArgs(filterArgs...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(7))
	mock.ExpectQuery(`^SELECT .* FROM \(SELECT w\.\* FROM workload w` + regexp.QuoteMeta(derivedLateral) + ` WHERE .* ORDER BY w\.created_at DESC, w\.uid ASC LIMIT 3\) w` +
		regexp.QuoteMeta(derivedLateral) + ` ORDER BY w\.created_at DESC, w\.uid ASC$`).WithArgs(filterArgs...).WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "u-1", name: "train-a", namespace: "team-a", workspace: "ws-a", kind: "PyTorchJob",
			user: "alice", phase: "Running", created: t1},
		workloadRow{uid: "u-2", name: "plain", namespace: "team-a", kind: "Deployment", created: t2, finished: t2.Add(time.Hour), deleted: t2.Add(2 * time.Hour)},
		workloadRow{uid: "u-3", name: "third", namespace: "team-a", kind: "Job", created: t2},
	))

	q := url.Values{"namespace": {"team-a"}, "workspace": {"ws-a"}, "kind": {"PyTorchJob"}, "phase": {"Running"}, "start": {start},
		"end": {end}, "limit": {"2"}}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads?"+q.Encode(), CallerDebugAgent, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	if body["total"] != float64(7) {
		t.Errorf("total = %v, want 7", body["total"])
	}
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	second := items[1].(map[string]any)
	if second["finished_at"] != "2026-12-08T10:00:00.123Z" || second["deleted_at"] != "2026-12-08T11:00:00.123Z" || second["id"] != "" {
		t.Errorf("second item = %v", second)
	}
	if first := items[0].(map[string]any); first["user"] != "alice" || first["phase"] != "Running" || second["user"] != "" {
		t.Errorf("user and phase = %v / %v", first, second)
	}
	if _, ok := items[0].(map[string]any)["finished_at"]; ok {
		t.Error("a running workload has finished_at")
	}

	token := body["continue"].(string)
	after, err := parseCursor(url.Values{"continue": {token}})
	if err != nil || !after.T.Equal(t2) || after.ID != "u-2" {
		t.Fatalf("continue = %q decodes to %+v, %v; want the last item's created_at with microseconds and uid", token, after, err)
	}

	// The next page continues after the last item, and has the same total. Without the phase and
	// start filters only the rows returned have their phase and end derived.
	mock.ExpectQuery(`^SELECT COUNT\(\*\) FROM workload w$`).WithoutArgs().WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(7))
	mock.ExpectQuery(`FROM \(SELECT w\.\* FROM workload w WHERE \(w\.created_at < \$1 OR \(w\.created_at = \$2 AND w\.uid > \$3\)\) ORDER BY`).
		WithArgs(t2, t2, "u-2").WillReturnRows(workloadRows())
	rec = send(t, a, http.MethodGet, "/dataplane/v1/workloads?continue="+token, CallerDebugAgent, "")
	body = decode(t, rec)
	if rec.Code != http.StatusOK || len(body["items"].([]any)) != 0 || body["continue"] != "" {
		t.Errorf("last page = %d %s, want 200, no items and no continue", rec.Code, rec.Body.String())
	}
}

func TestListWorkloadsLimit(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	mock.ExpectQuery(`COUNT`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`LIMIT 101\) w`).WillReturnRows(workloadRows())
	mock.ExpectQuery(`COUNT`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`LIMIT 501\) w`).WillReturnRows(workloadRows())

	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"items": []any{}, "total": 0, "continue": "", "server_time": testServerTime})
	send(t, a, http.MethodGet, "/dataplane/v1/workloads?limit=9000", CallerDebugAgent, "")
}

func TestListWorkloadsRejectsBadParameters(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, q := range []string{
		"limit=0", "limit=-1", "limit=ten",
		"start=yesterday", "end=2026-12-09",
		"start=2026-12-09T00:00:00Z&end=2026-12-08T00:00:00Z",
		"continue=not-a-token", "continue=e30",
	} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads?"+q, CallerDebugAgent, "")
		wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	}
}

func TestListWorkloadsPostgresDown(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`COUNT`).WillReturnError(errors.New("connection refused"))
	rec := send(t, newTestAPI(t, testConfig(), Stores{Postgres: pg}), http.MethodGet, "/dataplane/v1/workloads", CallerDebugAgent, "")
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, "postgres")
}

func TestPickWorkload(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	safeRow := Workload{ID: "train-a", SafeUID: "s-1", UID: "s-1", origin: originSaFE, createdAt: t0}
	oldObject := Workload{ID: "train-a", SafeUID: "s-1", UID: "k-1", createdAt: t0.Add(time.Hour)}
	newObject := Workload{ID: "train-a", SafeUID: "s-1", UID: "k-2", createdAt: t0.Add(2 * time.Hour)}
	all := []Workload{safeRow, oldObject, newObject}

	for _, tc := range []struct {
		name, key  string
		candidates []Workload
		want       string
	}{
		{"SaFE id resolves to the newest object", "train-a", all, "k-2"},
		{"SaFE uid resolves to the newest object, not the pushed row", "s-1", all, "k-2"},
		{"an object uid resolves to that object", "k-1", all, "k-1"},
		{"the pushed row when no object is recorded", "s-1", []Workload{safeRow}, "s-1"},
		{"the pushed row by SaFE id", "train-a", []Workload{safeRow}, "s-1"},
		{"a workload SaFE did not dispatch", "k-9", []Workload{{UID: "k-9", createdAt: t0}}, "k-9"},
		{"a row that matched on something else is not taken", "x", []Workload{{UID: "k-9", createdAt: t0}}, ""},
		{"nothing", "x", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pickWorkload(tc.key, tc.candidates)
			switch {
			case tc.want == "" && got != nil:
				t.Errorf("picked %s, want none", got.UID)
			case tc.want != "" && (got == nil || got.UID != tc.want):
				t.Errorf("picked %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestGetWorkloadResolvesAllThreeKeys(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	rows := func() *sqlmock.Rows {
		return workloadRows(
			workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", namespace: "team-a", kind: "PyTorchJob", created: t0.Add(time.Minute)},
			workloadRow{id: "train-a", safeUID: "s-1", uid: "s-1", name: "train-a", namespace: "team-a", kind: "Workload", phase: "Running", origin: originSaFE, created: t0},
		)
	}
	resolve := regexp.QuoteMeta(`WHERE w.uid = $1 OR w.labels->>'primus-safe.workload.uid' = $1 OR w.labels->>'primus-safe.workload.id' = $1 OR (w.origin = 'primus-safe' AND w.name = $1)`)
	for _, key := range []string{"train-a", "s-1", "k-1"} {
		mock.ExpectQuery(resolve).WithArgs(key).WillReturnRows(rows())
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/"+key, CallerDebugAgent, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", key, rec.Code, rec.Body.String())
		}
		if body := decode(t, rec); body["uid"] != "k-1" || body["id"] != "train-a" || body["safe_uid"] != "s-1" || body["server_time"] != testServerTime {
			t.Errorf("%s resolved to %v, want the object k-1", key, body)
		}
	}

	mock.ExpectQuery(resolve).WithArgs("gone").WillReturnRows(workloadRows())
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/gone", CallerDebugAgent, ""), http.StatusNotFound, CodeNotFound, "")
}

var instanceColumnNames = []string{"instance_id", "name", "namespace", "nodes", "ip", "state", "image", "exit_code",
	"created_at", "start_time", "end_time", "updated_at", "containers"}

func TestWorkloadInstances(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("train-a").WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", created: t0}))
	mock.ExpectQuery(`attname = 'containers'`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(`wi\.updated_at, wi\.containers\s+FROM workload_instance_reference r`).WithArgs("k-1", MaxInstances+1).WillReturnRows(
		sqlmock.NewRows(instanceColumnNames).
			AddRow("p-1", "train-a-master-0", "team-a", "node-01", "198.51.100.7", "RUNNING", "img:1", nil, t0, t0.Add(time.Minute), nil, t0.Add(time.Hour),
				[]byte(`[{"name":"main","image":"img:1","restart_count":2,"current":{"state":"running","started_at":"2026-12-09T06:30:00Z"},`+
					`"last_termination":{"exit_code":137,"signal":9,"reason":"OOMKilled","started_at":"2026-12-09T06:01:00Z","finished_at":"2026-12-09T06:29:59.5Z"}},`+
					`{"name":"sidecar","image":"side:1"}]`)).
			AddRow("p-2", "train-a-worker-0", "team-a", "node-02", "", "FAILED", "img:1", 137, t0, nil, t0.Add(2*time.Hour), nil,
				[]byte(`[{"name":"main","image":"img:1","current":{"state":"terminated","reason":"Error","message":"exit 1","exit_code":1,`+
					`"started_at":"2026-12-09T06:01:00Z","finished_at":"2026-12-09T08:00:00Z"}}]`)).
			AddRow("p-3", "train-a-worker-1", "team-a", "", "", "PENDING", "img:1", nil, t0, nil, nil, nil, nil))

	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"workload_uid": "k-1",
		"items": []any{
			map[string]any{"pod_uid": "p-1", "name": "train-a-master-0", "namespace": "team-a", "node": "node-01", "ip": "198.51.100.7",
				"phase": "RUNNING", "image": "img:1", "created_at": "2026-12-09T06:00:00.000Z", "started_at": "2026-12-09T06:01:00.000Z",
				"updated_at": "2026-12-09T07:00:00.000Z",
				"containers": []any{
					map[string]any{"name": "main", "image": "img:1", "state": "running", "restart_count": 2, "started_at": "2026-12-09T06:30:00.000Z",
						"last_termination": map[string]any{"exit_code": 137, "signal": 9, "reason": "OOMKilled",
							"started_at": "2026-12-09T06:01:00.000Z", "finished_at": "2026-12-09T06:29:59.500Z"}},
					map[string]any{"name": "sidecar", "image": "side:1", "state": "", "restart_count": 0},
				}},
			map[string]any{"pod_uid": "p-2", "name": "train-a-worker-0", "namespace": "team-a", "node": "node-02", "ip": "",
				"phase": "FAILED", "image": "img:1", "exit_code": 137, "created_at": "2026-12-09T06:00:00.000Z",
				"finished_at": "2026-12-09T08:00:00.000Z",
				"containers": []any{
					map[string]any{"name": "main", "image": "img:1", "state": "terminated", "restart_count": 0, "exit_code": 1, "reason": "Error",
						"message": "exit 1", "started_at": "2026-12-09T06:01:00.000Z", "finished_at": "2026-12-09T08:00:00.000Z"},
				}},
			map[string]any{"pod_uid": "p-3", "name": "train-a-worker-1", "namespace": "team-a", "node": "", "ip": "",
				"phase": "PENDING", "image": "img:1", "created_at": "2026-12-09T06:00:00.000Z"},
		},
		"server_time": testServerTime,
	})

	// The column is known now: it is not looked up again.
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("train-a").WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", created: t0}))
	mock.ExpectQuery(`wi\.containers\s+FROM workload_instance_reference r`).WillReturnRows(sqlmock.NewRows(instanceColumnNames))
	send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, "")
}

// A robust database without the containers column (one telemetry-gateway has not migrated) lists
// the instances without containers, and looks for the column again on the next request.
func TestWorkloadInstancesWithoutTheContainersColumn(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	for range 2 {
		mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
		mock.ExpectQuery(`attname = 'containers'`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		mock.ExpectQuery(`wi\.updated_at, NULL::jsonb\s+FROM workload_instance_reference r`).WithArgs("k-1", MaxInstances+1).WillReturnRows(
			sqlmock.NewRows(instanceColumnNames).AddRow("p-1", "w-0", "ns", "", "", "RUNNING", "", nil, t0, nil, nil, nil, nil))
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1/instances", CallerDebugAgent, "")
		if items := decode(t, rec)["items"].([]any); rec.Code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["containers"] != nil {
			t.Errorf("status %d body %s", rec.Code, rec.Body.String())
		}
	}
}

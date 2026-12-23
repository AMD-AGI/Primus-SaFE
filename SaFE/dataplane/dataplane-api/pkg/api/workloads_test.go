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
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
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

// TestListWorkloadsByWorkspaceAgainstTheSchema: the workspace of a workload SaFE dispatched is its
// label, else its namespace, so the filter finds the rows whose object lacks the label. A row SaFE
// did not dispatch has none.
func TestListWorkloadsByWorkspaceAgainstTheSchema(t *testing.T) {
	db := dbtest.Open(t)
	if _, err := db.Exec(`INSERT INTO workload (uid, infra_type, kind, name, namespace, origin, labels, created_at) VALUES
		('labelled', 'kubernetes', 'PyTorchJob', 'train-a', 'team-a', '',
			'{"primus-safe.workload.id": "train-a", "primus-safe.workload.uid": "s-old", "primus-safe.workspace.id": "team-a"}', '2026-12-09T01:00:00Z'),
		('rerun', 'kubernetes', 'PyTorchJob', 'train-a', 'team-a', '',
			'{"primus-safe.workload.id": "train-a", "primus-safe.workload.uid": "s-new"}', '2026-12-09T02:00:00Z'),
		('elsewhere', 'kubernetes', 'PyTorchJob', 'train-b', 'team-a', '',
			'{"primus-safe.workload.id": "train-b", "primus-safe.workspace.id": "ws-b"}', '2026-12-09T03:00:00Z'),
		('empty-id', 'kubernetes', 'Deployment', 'plain-a', 'team-a', '', '{"primus-safe.workload.id": ""}', '2026-12-09T04:00:00Z'),
		('plain', 'kubernetes', 'Deployment', 'plain-b', 'team-a', '', NULL, '2026-12-09T05:00:00Z'),
		('pushed', 'kubernetes', 'Workload', 'train-c', 'team-a', 'primus-safe', NULL, '2026-12-09T06:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	a := newTestAPI(t, testConfig(), Stores{Postgres: store.NewPostgres(db, 5*time.Second)})
	for query, want := range map[string]string{
		"workspace=team-a":            "pushed/team-a rerun/team-a labelled/team-a",
		"workspace=team-a&id=train-a": "rerun/team-a labelled/team-a",
		"workspace=ws-b":              "elsewhere/ws-b",
		"namespace=team-a":            "pushed/team-a plain/ empty-id/ elsewhere/ws-b rerun/team-a labelled/team-a",
	} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads?"+query, CallerDebugAgent, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", query, rec.Code, rec.Body.String())
		}
		body := decode(t, rec)
		var got []string
		for _, item := range body["items"].([]any) {
			w := item.(map[string]any)
			got = append(got, w["uid"].(string)+"/"+w["workspace"].(string))
		}
		if strings.Join(got, " ") != want || body["total"] != float64(len(got)) {
			t.Errorf("%s: %v of %v, want %s", query, got, body["total"], want)
		}
	}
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
		regexp.QuoteMeta(derivedLateral+gpusLateral+deletedLateral) + ` ORDER BY w\.created_at DESC, w\.uid ASC$`).WithArgs(filterArgs...).WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "u-1", name: "train-a", namespace: "team-a", workspace: "ws-a", kind: "PyTorchJob",
			user: "alice", phase: "Running", created: t1},
		workloadRow{uid: "u-2", name: "plain", namespace: "team-a", kind: "Deployment", created: t2, finished: t2.Add(time.Hour), deleted: t2.Add(2 * time.Hour)},
		workloadRow{uid: "u-3", name: "third", namespace: "team-a", kind: "Job", created: t2},
	))
	// The stops are read for the page only, not for the row that tells there is a next page.
	expectSchema(mock, allSchema)
	expectWorkloadStops(mock, []string{"u-1", "u-2"},
		[]any{"u-2", "workload=plain stopReason=timeout: the workload ran out of time", t2.Add(30 * time.Minute)})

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
	if stop, ok := items[0].(map[string]any)["stop"]; !ok || stop != nil {
		t.Errorf("first stop = %v (present %v), want null", stop, ok)
	}
	jsonEqual(t, mustJSON(second["stop"]), map[string]any{"kind": "timeout", "actor": "platform", "time": "2026-12-08T09:30:00.123Z",
		"message": "the workload ran out of time"})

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
	for i, key := range []string{"train-a", "s-1", "k-1"} {
		mock.ExpectQuery(resolve).WithArgs(key).WillReturnRows(rows())
		if i == 0 {
			expectSchema(mock, allSchema)
		}
		expectWorkloadStops(mock, []string{"k-1"})
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/"+key, CallerDebugAgent, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", key, rec.Code, rec.Body.String())
		}
		body := decode(t, rec)
		if body["uid"] != "k-1" || body["id"] != "train-a" || body["safe_uid"] != "s-1" || body["server_time"] != testServerTime {
			t.Errorf("%s resolved to %v, want the object k-1", key, body)
		}
		if stop, ok := body["stop"]; !ok || stop != nil {
			t.Errorf("%s: stop = %v (present %v), want null", key, stop, ok)
		}
	}

	mock.ExpectQuery(resolve).WithArgs("gone").WillReturnRows(workloadRows())
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/gone", CallerDebugAgent, ""), http.StatusNotFound, CodeNotFound, "")
}

var instanceColumnNames = []string{"instance_id", "name", "namespace", "nodes", "ip", "state", "image", "exit_code",
	"created_at", "start_time", "end_time", "updated_at", "containers", "pod_status", "fail_reason", "fail_detail"}

// expectSchema expects the lookup of the optional columns and tables, answered with s.
func expectSchema(mock sqlmock.Sqlmock, s storeSchema) {
	mock.ExpectQuery(`attname = 'containers'`).WillReturnRows(sqlmock.NewRows([]string{"containers", "pod_status", "fail_detail", "container_event"}).
		AddRow(s.containers, s.podStatus, s.failDetail, s.containerEvent))
}

var allSchema = storeSchema{true, true, true, true}

// expectNoInstanceStopEvents expects the stop events of pods, of which there are none.
func expectNoInstanceStopEvents(mock sqlmock.Sqlmock, pods ...string) {
	mock.ExpectQuery(`^SELECT DISTINCT ON \(pod_uid\)`).WithArgs(pgArray(pods...), pgArray(stopEventReasons...)).
		WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "message", "first_timestamp"}))
	expectNoImagePulls(mock, pods...)
}

// imagePullsPattern matches imagePullsQuery; its second argument, the pods' first starts, is checked
// on Postgres (TestInstanceStatusFieldsOnPostgres).
const imagePullsPattern = `^WITH p AS \(\s+SELECT pod, NULLIF\(start, ''\)::timestamptz`

func expectNoImagePulls(mock sqlmock.Sqlmock, pods ...string) {
	mock.ExpectQuery(imagePullsPattern).WithArgs(pgArray(pods...), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "pulling", "pulled"}))
}

// A store that fails the image pulls query, or answers it with a row that cannot be read, fails the
// instance list with 503, as for the stop events.
func TestWorkloadInstancesFailWithTheImagePulls(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	for name, pulls := range map[string]func(*sqlmock.ExpectedQuery){
		"query": func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("connection refused")) },
		"row": func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "pulling", "pulled"}).AddRow("p-1", "not a time", nil))
		},
	} {
		pg, mock := mockPostgres(t)
		a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
		mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("train-a").WillReturnRows(workloadRows(
			workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", created: t0}))
		expectSchema(mock, allSchema)
		mock.ExpectQuery(`FROM workload_instance_reference r`).WithArgs("k-1", MaxInstances+1).WillReturnRows(
			sqlmock.NewRows(instanceColumnNames).
				AddRow("p-1", "train-a-master-0", "team-a", "node-01", "", "RUNNING", "img:1", nil, t0, nil, nil, nil, nil, nil, "", ""))
		mock.ExpectQuery(`^SELECT DISTINCT ON \(pod_uid\)`).WillReturnRows(sqlmock.NewRows([]string{"pod_uid", "message", "first_timestamp"}))
		pulls(mock.ExpectQuery(imagePullsPattern).WithArgs(pgArray("p-1"), sqlmock.AnyArg()))
		wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, ""),
			http.StatusServiceUnavailable, CodeStoreUnavailable, "postgres")
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWorkloadInstances(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("train-a").WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", created: t0}))
	expectSchema(mock, allSchema)
	mock.ExpectQuery(`wi\.updated_at, wi\.containers, wi\.pod_status,\s+COALESCE\(wi\.fail_reason, ''\), COALESCE\(wi\.fail_detail, ''\)\s+FROM workload_instance_reference r`).
		WithArgs("k-1", MaxInstances+1).WillReturnRows(
		sqlmock.NewRows(instanceColumnNames).
			AddRow("p-1", "train-a-master-0", "team-a", "node-01", "198.51.100.7", "RUNNING", "img:1", nil, t0, t0.Add(time.Minute), nil, t0.Add(time.Hour),
				[]byte(`[{"name":"main","image":"img:1","restart_count":2,"current":{"state":"running","started_at":"2026-12-09T06:30:00Z"},`+
					`"last_termination":{"exit_code":137,"signal":9,"reason":"OOMKilled","started_at":"2026-12-09T06:01:00Z","finished_at":"2026-12-09T06:29:59.5Z"}},`+
					`{"name":"sidecar","image":"side:1"}]`), nil, "", "").
			AddRow("p-2", "train-a-worker-0", "team-a", "node-02", "", "FAILED", "img:1", 137, t0, nil, t0.Add(2*time.Hour), nil,
				[]byte(`[{"name":"main","image":"img:1","current":{"state":"terminated","reason":"Error","message":"exit 1","exit_code":1,`+
					`"started_at":"2026-12-09T06:01:00Z","finished_at":"2026-12-09T08:00:00Z"}}]`), nil, "", "").
			AddRow("p-3", "train-a-worker-1", "team-a", "", "", "PENDING", "img:1", nil, t0, nil, nil, nil, nil, nil, "", ""))
	expectNoInstanceStopEvents(mock, "p-1", "p-2", "p-3")

	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"workload_uid": "k-1",
		"items": []any{
			map[string]any{"pod_uid": "p-1", "name": "train-a-master-0", "namespace": "team-a", "node": "node-01", "ip": "198.51.100.7",
				"phase": "RUNNING", "image": "img:1", "created_at": "2026-12-09T06:00:00.000Z", "started_at": "2026-12-09T06:01:00.000Z",
				"pending_seconds": 60, "updated_at": "2026-12-09T07:00:00.000Z", "stop": nil,
				"containers": []any{
					map[string]any{"name": "main", "image": "img:1", "state": "running", "restart_count": 2, "started_at": "2026-12-09T06:30:00.000Z",
						"last_termination": map[string]any{"exit_code": 137, "signal": 9, "reason": "OOMKilled",
							"started_at": "2026-12-09T06:01:00.000Z", "finished_at": "2026-12-09T06:29:59.500Z"}},
					map[string]any{"name": "sidecar", "image": "side:1", "state": "", "restart_count": 0},
				}},
			map[string]any{"pod_uid": "p-2", "name": "train-a-worker-0", "namespace": "team-a", "node": "node-02", "ip": "",
				"phase": "FAILED", "image": "img:1", "exit_code": 137, "created_at": "2026-12-09T06:00:00.000Z",
				"pending_seconds": 60, "finished_at": "2026-12-09T08:00:00.000Z", "stop": nil,
				"containers": []any{
					map[string]any{"name": "main", "image": "img:1", "state": "terminated", "restart_count": 0, "exit_code": 1, "reason": "Error",
						"message": "exit 1", "started_at": "2026-12-09T06:01:00.000Z", "finished_at": "2026-12-09T08:00:00.000Z"},
				}},
			map[string]any{"pod_uid": "p-3", "name": "train-a-worker-1", "namespace": "team-a", "node": "", "ip": "",
				"phase": "PENDING", "image": "img:1", "created_at": "2026-12-09T06:00:00.000Z", "stop": nil},
		},
		"server_time": testServerTime,
	})

	// The columns are known now: they are not looked up again.
	mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("train-a").WillReturnRows(workloadRows(
		workloadRow{id: "train-a", safeUID: "s-1", uid: "k-1", name: "train-a", created: t0}))
	mock.ExpectQuery(`wi\.containers, wi\.pod_status,\s+.*FROM workload_instance_reference r`).WillReturnRows(sqlmock.NewRows(instanceColumnNames))
	send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, "")
}

// A robust database without the columns telemetry-gateway's migration 0002 adds, nor Robust's
// fail_reason and fail_detail, nor container_event, lists the instances without containers and
// with a null stop, and looks for them again on the next request.
func TestWorkloadInstancesWithoutTheOptionalColumns(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	t0 := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	for range 2 {
		mock.ExpectQuery(`FROM workload w WHERE w.uid = \$1`).WithArgs("k-1").WillReturnRows(workloadRows(workloadRow{uid: "k-1", created: t0}))
		expectSchema(mock, storeSchema{})
		mock.ExpectQuery(`wi\.updated_at, NULL::jsonb, NULL::jsonb,\s+COALESCE\(NULL::text, ''\), COALESCE\(NULL::text, ''\)\s+FROM workload_instance_reference r`).
			WithArgs("k-1", MaxInstances+1).WillReturnRows(
			sqlmock.NewRows(instanceColumnNames).AddRow("p-1", "w-0", "ns", "", "", "RUNNING", "", nil, t0, nil, nil, nil, nil, nil, "", ""))
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1/instances", CallerDebugAgent, "")
		items := decode(t, rec)["items"].([]any)
		if rec.Code != http.StatusOK || len(items) != 1 || items[0].(map[string]any)["containers"] != nil {
			t.Errorf("status %d body %s", rec.Code, rec.Body.String())
		}
		if stop, ok := items[0].(map[string]any)["stop"]; !ok || stop != nil {
			t.Errorf("stop = %v (present %v), want null", stop, ok)
		}
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var alertColumnNames = []string{"id", "fingerprint", "alert_name", "severity", "status", "source", "node_name", "workload_id",
	"message", "labels", "annotations", "fired_at", "resolved_at", "last_seen"}

const (
	sampleAlertFP    = "3f9c2a71d4e8b6050c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f6a7b8c9d0e1f2a3b"
	sampleResolvedFP = "8d41b2c3a4f5e6d7c8b9a0f1e2d3c4b5a6f7e8d9c0b1a2f3e4d5c6b7a8f9e0d1"
)

func sampleAlertRow(r *sqlmock.Rows) *sqlmock.Rows {
	return r.AddRow(1042, sampleAlertFP, "GPUHang", "critical", "firing", "metric", "node-02", samplePushed.uid,
		"GPU 3 on node-02 is hung",
		[]byte(`{"alertname":"GPUHang","entity_scope":"gpu","gpu_id":"3","node":"node-02","workload":"`+samplePushed.uid+`"}`),
		[]byte(`{"summary":"GPU 3 on node-02 is hung"}`), at("2026-12-09T07:02:30Z"), nil, at("2026-12-09T07:19:30Z"))
}

func alertsListFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	rows := sampleAlertRow(sqlmock.NewRows(alertColumnNames)).
		AddRow(1017, sampleResolvedFP, "RDMALinkDown", "warning", "resolved", "metric", "node-02", "", "mlx5_0 on node-02 is down",
			[]byte(`{"alertname":"RDMALinkDown","entity_scope":"rdma","node":"node-02","rdma_dev":"mlx5_0"}`), nil,
			at("2026-12-09T05:10:00Z"), at("2026-12-09T05:40:12Z"), at("2026-12-09T05:38:00Z"))
	mock.ExpectQuery(`FROM alert_events WHERE node_name = \$1 AND \(resolved_at IS NULL OR resolved_at >= \$2\) ORDER BY fired_at DESC, id DESC LIMIT 51$`).
		WithArgs("node-02", at("2026-12-09T00:00:00Z")).WillReturnRows(rows)
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func alertsLatestFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	cols := append(append([]string{}, alertColumnNames...), "firings")
	mock.ExpectQuery(`AS rn FROM alert_events WHERE \(resolved_at IS NULL OR resolved_at >= \$1\) AND fingerprint <> ''\) t WHERE rn = 1 AND status = \$2 ORDER BY fired_at DESC, id DESC LIMIT 51$`).
		WithArgs(at("2026-12-02T00:00:00Z"), "firing").
		WillReturnRows(sqlmock.NewRows(cols).AddRow(1042, sampleAlertFP, "GPUHang", "critical", "firing", "metric", "node-02", samplePushed.uid,
			"GPU 3 on node-02 is hung",
			[]byte(`{"alertname":"GPUHang","entity_scope":"gpu","gpu_id":"3","node":"node-02","workload":"`+samplePushed.uid+`"}`),
			[]byte(`{"summary":"GPU 3 on node-02 is hung"}`), at("2026-12-09T07:02:30Z"), nil, at("2026-12-09T07:19:30Z"), 3))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func alertGetFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`FROM alert_events WHERE id = \$1$`).WithArgs(int64(1042)).
		WillReturnRows(sampleAlertRow(sqlmock.NewRows(alertColumnNames)))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

// Every filter is a condition, the range selects the alerts firing during it, and the cursor pages
// on fired_at and id.
func TestListAlertsFiltersAndPages(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	start, end := at("2026-12-09T00:00:00Z"), at("2026-12-09T08:00:00Z")
	fired := at("2026-12-09T07:02:30.123456Z")
	mock.ExpectQuery(`FROM workload w WHERE w\.uid = \$1 OR`).WithArgs("w-1").WillReturnRows(sqlmock.NewRows(workloadColumnNames))
	mock.ExpectQuery(`FROM alert_events WHERE status = \$1 AND severity = \$2 AND source = \$3 AND alert_name = \$4 AND node_name = \$5 AND `+
		`workload_id = ANY\(\$6\) AND fingerprint = \$7 AND fired_at <= \$8 AND \(resolved_at IS NULL OR resolved_at >= \$9\) ORDER BY fired_at DESC, id DESC LIMIT 2$`).
		WithArgs("firing", "critical", "metric", "GPUHang", "node-02", pgArray("w-1"), fpFull, end, start).
		WillReturnRows(sqlmock.NewRows(alertColumnNames).
			AddRow(7, fpFull, "GPUHang", "critical", "firing", "metric", "node-02", "w-1", "", nil, nil, fired, nil, fired).
			AddRow(3, fpFull, "GPUHang", "critical", "firing", "metric", "node-02", "w-1", "", nil, nil, fired, nil, fired))
	q := url.Values{"status": {"firing"}, "severity": {"critical"}, "source": {"metric"}, "alert_name": {"GPUHang"}, "node": {"node-02"},
		"workload": {"w-1"}, "fingerprint": {fpFull}, "start": {"2026-12-09T00:00:00Z"}, "end": {"2026-12-09T08:00:00Z"}, "limit": {"1"}}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/alerts?"+q.Encode(), CallerSaFEAPIServer, "")
	body := decode(t, rec)
	items, _ := body["items"].([]any)
	if rec.Code != http.StatusOK || len(items) != 1 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	jsonEqual(t, mustJSON(items[0]), map[string]any{
		"id": 7, "fingerprint": fpFull, "alert_name": "GPUHang", "severity": "critical", "status": "firing", "source": "metric",
		"node_name": "node-02", "workload_id": "w-1", "message": "", "labels": map[string]any{}, "annotations": map[string]any{},
		"fired_at": "2026-12-09T07:02:30.123Z", "resolved_at": nil, "last_seen": "2026-12-09T07:02:30.123Z",
	})

	mock.ExpectQuery(`WHERE \(fired_at < \$1 OR \(fired_at = \$2 AND id < \$3\)\) ORDER BY`).
		WithArgs(fired, fired, int64(7)).WillReturnRows(sqlmock.NewRows(alertColumnNames))
	rec = send(t, a, http.MethodGet, "/dataplane/v1/alerts?continue="+body["continue"].(string), CallerSaFEAPIServer, "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"items": []any{}, "continue": "", "server_time": testServerTime})
}

// workload takes what GET /workloads/{uid} takes: the alerts of the workload it resolves to are listed,
// under the object's uid or the SaFE uid; a key that names no workload is matched as it is.
func TestListAlertsResolvesTheWorkload(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	expectResolve(mock, samplePushed.id)
	mock.ExpectQuery(`FROM alert_events WHERE workload_id = ANY\(\$1\) ORDER BY`).
		WithArgs(pgArray(samplePushed.id, sampleObject.uid, sampleObject.safeUID)).WillReturnRows(sqlmock.NewRows(alertColumnNames))
	rec := send(t, a, http.MethodGet, "/dataplane/v1/alerts?workload="+samplePushed.id, CallerSaFEAPIServer, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("by SaFE id: %d %s", rec.Code, rec.Body.String())
	}

	mock.ExpectQuery(`FROM workload w WHERE w\.uid = \$1 OR`).WithArgs("gone").WillReturnRows(sqlmock.NewRows(workloadColumnNames))
	mock.ExpectQuery(`FROM alert_events WHERE workload_id = ANY\(\$1\) ORDER BY`).
		WithArgs(`{"gone"}`).WillReturnRows(sqlmock.NewRows(alertColumnNames))
	if rec := send(t, a, http.MethodGet, "/dataplane/v1/alerts?workload=gone", CallerSaFEAPIServer, ""); rec.Code != http.StatusOK {
		t.Fatalf("an unknown key: %d %s", rec.Code, rec.Body.String())
	}

	mock.ExpectQuery(`FROM workload w WHERE w\.uid = \$1 OR`).WithArgs("x").WillReturnError(errors.New(sampleDialError))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts?workload=x", CallerSaFEAPIServer, ""), http.StatusServiceUnavailable,
		CodeStoreUnavailable, "postgres")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A JSONB null, or a value that is not a string, is an empty map or left out, as the contract has it.
func TestStringMap(t *testing.T) {
	for in, want := range map[string]int{"": 0, "null": 0, "not json": 0, `{"a":"x","b":1,"c":null}`: 1} {
		if got := stringMap([]byte(in)); got == nil || len(got) != want {
			t.Errorf("%q: %v", in, got)
		}
	}
}

func TestListAlertsStoreFailures(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	mock.ExpectQuery(`FROM alert_events`).WillReturnError(errors.New(sampleDialError))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts", CallerSaFEAPIServer, ""), http.StatusServiceUnavailable,
		CodeStoreUnavailable, "postgres")
	mock.ExpectQuery(`FROM alert_events`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts", CallerSaFEAPIServer, ""), http.StatusServiceUnavailable,
		CodeStoreUnavailable, "postgres")
	wantError(t, send(t, newTestAPI(t, testConfig(), Stores{}), http.MethodGet, "/dataplane/v1/alerts", CallerSaFEAPIServer, ""),
		http.StatusServiceUnavailable, CodeStoreUnavailable, "postgres")
}

var fpFull = strings.Repeat("ab", 32)

// latest=true gives the newest firing of each alert in the range with how many it had; the state and the cursor
// apply to that firing, and a fingerprint shorter than 64 digits is a prefix.
func TestListAlertsLatest(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	start := at("2026-12-02T00:00:00Z")
	fired := at("2026-12-09T07:02:30Z")
	mock.ExpectQuery(`^SELECT .*, firings FROM \(SELECT \*, COUNT\(\*\) OVER \(PARTITION BY fingerprint\) AS firings, `+
		`ROW_NUMBER\(\) OVER \(PARTITION BY fingerprint ORDER BY fired_at DESC, id DESC\) AS rn FROM alert_events `+
		`WHERE node_name = \$1 AND fingerprint >= \$2 AND fingerprint < \$3 AND \(resolved_at IS NULL OR resolved_at >= \$4\) AND fingerprint <> ''\) t `+
		`WHERE rn = 1 AND status = \$5 ORDER BY fired_at DESC, id DESC LIMIT 2$`).
		WithArgs("node-02", "abababababababab", "ababababababababg", start, "firing").
		WillReturnRows(sqlmock.NewRows(append(alertColumnNames, "firings")).
			AddRow(9, fpFull, "GPUHang", "critical", "firing", "metric", "node-02", "", "", nil, nil, fired, nil, fired, 3).
			AddRow(4, fpFull, "GPUHang", "critical", "firing", "metric", "node-02", "", "", nil, nil, fired, nil, fired, 1))
	q := url.Values{"latest": {"true"}, "status": {"firing"}, "node": {"node-02"}, "fingerprint": {"abababababababab"},
		"start": {"2026-12-02T00:00:00Z"}, "limit": {"1"}}
	rsp := send(t, a, http.MethodGet, "/dataplane/v1/alerts?"+q.Encode(), CallerSaFEAPIServer, "")
	body := decode(t, rsp)
	items, _ := body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["firings"] != float64(3) {
		t.Fatalf("status %d, body %s", rsp.Code, rsp.Body.String())
	}

	mock.ExpectQuery(`\) t WHERE rn = 1 AND \(fired_at < \$\d OR \(fired_at = \$\d AND id < \$\d\)\) ORDER BY`).
		WithArgs(fired, fired, int64(9)).WillReturnRows(sqlmock.NewRows(append(alertColumnNames, "firings")))
	rsp = send(t, a, http.MethodGet, "/dataplane/v1/alerts?latest=1&continue="+body["continue"].(string), CallerSaFEAPIServer, "")
	if rsp.Code != http.StatusOK {
		t.Errorf("next page: %d %s", rsp.Code, rsp.Body.String())
	}
}

func TestListAlertsRejectsBadArguments(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, query := range []string{"status=pending", "limit=0", "start=yesterday", "continue=x", "latest=maybe",
		"fingerprint=fp-1", "fingerprint=abc",
		"continue=" + (cursor{T: time.Now(), ID: "abc"}).encode()} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/alerts?"+query, CallerSaFEAPIServer, "")
		wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	}
}

func TestGetAlert(t *testing.T) {
	pg, mock := mockPostgres(t)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	for _, id := range []string{"x", "0", "-3"} {
		wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts/"+id, CallerSaFEAPIServer, ""), http.StatusBadRequest, CodeInvalidArgument, "")
	}
	mock.ExpectQuery(`FROM alert_events WHERE id = \$1$`).WithArgs(int64(9)).WillReturnRows(sqlmock.NewRows(alertColumnNames))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts/9", CallerSaFEAPIServer, ""), http.StatusNotFound, CodeNotFound, "")
	mock.ExpectQuery(`FROM alert_events WHERE id = \$1$`).WithArgs(int64(9)).WillReturnError(errors.New(sampleDialError))
	wantError(t, send(t, a, http.MethodGet, "/dataplane/v1/alerts/9", CallerSaFEAPIServer, ""), http.StatusServiceUnavailable,
		CodeStoreUnavailable, "postgres")
}

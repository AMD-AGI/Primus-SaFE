/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

var hourlyColumnNames = []string{"dimension_value", "stat_hour", "avg_utilization", "p50_utilization", "p90_utilization",
	"p95_utilization", "total_gpus", "allocated_gpus", "allocation_rate", "total_gpu_hours", "no_data"}

func hourlyWorkloadFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	start, end := at("2026-12-09T05:00:00Z"), at("2026-12-09T07:00:00Z")
	args := []driver.Value{"workload", start, end, "train-x7k2p", "train-x7k2p", "team-a"}
	where := `WHERE dimension_type = \$1 AND stat_hour >= \$2 AND stat_hour <= \$3 AND dimension_value IN \(SELECT w\.uid FROM workload w WHERE w\.uid = COALESCE\(NULLIF\(w\.root_uid, ''\), w\.uid\) AND \(w\.name = \$4 OR w\.uid = \$5\) AND w\.namespace = \$6\)`
	mock.ExpectQuery(`^SELECT COUNT\(\*\) FROM gpu_hourly_stats ` + where + `$`).WithArgs(args...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	uid := samplePushed.uid
	mock.ExpectQuery(where + ` ORDER BY stat_hour DESC NULLS LAST, stat_hour DESC, dimension_value LIMIT 50 OFFSET 0$`).WithArgs(args...).
		WillReturnRows(sqlmock.NewRows(hourlyColumnNames).
			AddRow(uid, at("2026-12-09T06:00:00Z"), 41.25, 40.0, 63.0, 70.5, 0, 16, 0.0, 16.0, false).
			AddRow(uid, at("2026-12-09T05:00:00Z"), nil, nil, nil, nil, 0, 16, 0.0, 16.0, true))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func hourlyNodeFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	args := []driver.Value{"node", at("2026-12-09T05:00:00Z"), at("2026-12-09T07:00:00Z"), "node-01"}
	mock.ExpectQuery(`COUNT\(\*\).* AND dimension_value = \$4$`).WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`ORDER BY stat_hour ASC NULLS LAST, stat_hour DESC, dimension_value LIMIT 24 OFFSET 0$`).WithArgs(args...).
		WillReturnRows(sqlmock.NewRows(hourlyColumnNames).
			AddRow("node-01", at("2026-12-09T06:00:00Z"), 87.5, 90.0, 98.0, 100.0, 8, 6, 75.0, 6.0, false))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

var overviewColumnNames = []string{"total_nodes", "total_gpus", "allocated_gpus", "running_workloads", "healthy_nodes",
	"faulted_nodes", "avg_utilization", "updated_at"}

func overviewFixture(t *testing.T, _ *contractSample) http.Handler {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`FROM cluster_overview_cache WHERE id = 1$`).WillReturnRows(sqlmock.NewRows(overviewColumnNames).
		AddRow(12, 96, 72, 9, 11, 1, 58.4, at("2026-12-09T07:15:00Z")))
	return newTestAPI(t, testConfig(), Stores{Postgres: pg})
}

func TestHourlyStatsRejectsWhatLensCompatRejected(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	const base = "/dataplane/v1/gpu-aggregation/"
	for target, want := range map[string]int{
		base + "workload/hourly-stats?end_time=2026-12-09T07:00:00Z":                                                         http.StatusBadRequest,
		base + "workload/hourly-stats?start_time=2026-12-09T05:00:00Z":                                                       http.StatusBadRequest,
		base + "workload/hourly-stats?start_time=yesterday&end_time=2026-12-09T07:00:00Z":                                    http.StatusBadRequest,
		base + "cluster/hourly-stats?start_time=2026-12-09T08:00:00Z&end_time=2026-12-09T07:00:00Z":                          http.StatusBadRequest,
		base + "cluster/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z&page=x":                   http.StatusBadRequest,
		base + "cluster/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z&page=9223372036854775807": http.StatusBadRequest,
		base + "cluster/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z&page=102&page_size=10000": http.StatusBadRequest,
		base + "workloads/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z":                        http.StatusNotFound,
		base + "label/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z":                            http.StatusNotFound,
	} {
		code := CodeInvalidArgument
		if want == http.StatusNotFound {
			code = CodeNotFound
		}
		wantError(t, send(t, a, "GET", target, "", ""), want, code, "")
	}
}

func TestHourlyStatsPagesAndOrdersAsRobustDid(t *testing.T) {
	pg, mock := mockPostgres(t)
	args := []driver.Value{"cluster", at("2026-12-09T05:00:00Z"), at("2026-12-09T07:00:00Z")}
	mock.ExpectQuery(`COUNT`).WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(25))
	// A page size beyond 10000 is the default 50, as robust-api's; utilization orders by the average.
	mock.ExpectQuery(`ORDER BY avg_utilization DESC NULLS LAST, stat_hour DESC, dimension_value LIMIT 50 OFFSET 50$`).WithArgs(args...).
		WillReturnRows(sqlmock.NewRows(hourlyColumnNames))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/cluster/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z&page=2&page_size=20000&order_by=utilization", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	jsonEqual(t, rec.Body.Bytes(), map[string]any{
		"meta":        map[string]any{"code": 2000},
		"data":        map[string]any{"total": 25, "page": 2, "page_size": 50, "total_pages": 1, "data": []any{}},
		"server_time": testServerTime,
	})
}

func TestHourlyStatsOfAWorkspaceTakesTheNamespaceParameter(t *testing.T) {
	pg, mock := mockPostgres(t)
	args := []driver.Value{"workspace", at("2026-12-09T05:00:00Z"), at("2026-12-09T07:00:00Z"), "team-a"}
	mock.ExpectQuery(`AND dimension_value = \$4$`).WithArgs(args...).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`LIMIT 50 OFFSET 0$`).WithArgs(args...).WillReturnRows(sqlmock.NewRows(hourlyColumnNames))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	if rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/workspace/hourly-stats?namespace=team-a&start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestHourlyStatsWhenPostgresIsDownIs503(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`COUNT`).WillReturnError(errors.New(sampleDialError))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/node/hourly-stats?start_time=2026-12-09T05:00:00Z&end_time=2026-12-09T07:00:00Z", "", "")
	wantError(t, rec, http.StatusServiceUnavailable, CodeStoreUnavailable, store.Postgres)
}

func TestOverviewBeforeTheFirstOneIsNull(t *testing.T) {
	pg, mock := mockPostgres(t)
	mock.ExpectQuery(`FROM cluster_overview_cache`).WillReturnRows(sqlmock.NewRows(overviewColumnNames))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/overview", "", "")
	jsonEqual(t, rec.Body.Bytes(), map[string]any{"meta": map[string]any{"code": 2000}, "data": nil, "server_time": testServerTime})
}

// TestHourlyStatsAgainstTheSchema runs the queries against the migrated schema: a workload's rows
// are found by its SaFE workload id and workspace, a uid given as the name is matched within the
// namespace, and stored utilization stays within 0 to 100.
func TestHourlyStatsAgainstTheSchema(t *testing.T) {
	db := dbtest.Open(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid) VALUES
		('w1', 'kubernetes', 'Workload', 'train-x7k2p', 'team-a', 'w1'),
		('c1', 'kubernetes', 'PyTorchJob', 'train-x7k2p', 'team-a', 'w1'),
		('w2', 'kubernetes', 'Workload', 'train-x7k2p', 'team-b', 'w2'),
		('w3', 'kubernetes', 'Workload', 'w2', 'team-a', 'w3')`)
	h := at("2026-12-09T06:00:00Z")
	exec(`INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization, allocated_gpus, total_gpu_hours) VALUES
		('workload', 'w1', $1, 40, 8, 8), ('workload', 'c1', $1, 99, 8, 8), ('workload', 'w2', $1, 10, 1, 1),
		('workload', 'w3', $1, 20, 2, 2), ('workload', 'w1', $2, 104, 8, 8)`, h, h.Add(-time.Hour))
	exec(`INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization, no_data) VALUES ('workload', 'w1', $1, NULL, TRUE)`, h.Add(-2*time.Hour))
	a := newTestAPI(t, testConfig(), Stores{Postgres: store.NewPostgres(db, 5*time.Second)})
	rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/workload/hourly-stats?namespace=team-a&workload_name=train-x7k2p&start_time=2026-12-09T00:00:00Z&end_time=2026-12-09T07:00:00Z&order_direction=asc", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	body := decode(t, rec)
	rows := body["data"].(map[string]any)["data"].([]any)
	if len(rows) != 3 {
		t.Fatalf("rows = %v, want w1's three hours only", rows)
	}
	first, second, third := rows[0].(map[string]any), rows[1].(map[string]any), rows[2].(map[string]any)
	if first["no_data"] != true || first["avg_utilization"] != nil || second["avg_utilization"] != 100.0 || third["avg_utilization"] != 40.0 ||
		third["dimension_value"] != "w1" || third["stat_hour"] != "2026-12-09T06:00:00Z" || third["total_gpu_hours"] != 8.0 {
		t.Errorf("rows = %v", rows)
	}

	// w3 of team-a is named w2, the uid of team-b's workload: within team-a, w2 is w3.
	for query, want := range map[string][]any{
		"namespace=team-a&workload_name=w2": {"w3"},
		"namespace=team-b&workload_name=w2": {"w2"},
		"namespace=team-a&workload_name=w1": {"w1", "w1", "w1"},
		"namespace=team-b&workload_name=w1": {},
		"workload_name=w2":                  {"w2", "w3"},
	} {
		rec := send(t, a, "GET", "/dataplane/v1/gpu-aggregation/workload/hourly-stats?"+query+"&start_time=2026-12-09T00:00:00Z&end_time=2026-12-09T07:00:00Z&order_by=utilization&order_direction=asc", "", "")
		got := []any{}
		for _, row := range decode(t, rec)["data"].(map[string]any)["data"].([]any) {
			got = append(got, row.(map[string]any)["dimension_value"])
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: dimension values %v, want %v", query, got, want)
		}
	}

	rec = send(t, a, "GET", "/dataplane/v1/gpu-aggregation/overview", "", "")
	if body := decode(t, rec); body["data"] != nil {
		t.Errorf("overview before the first = %v", body)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM gpu_hourly_stats`).Scan(&n); err != nil || n != 6 {
		t.Errorf("rows = %d, %v", n, err)
	}
}

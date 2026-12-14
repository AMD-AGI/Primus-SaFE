/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const trainingPath = "/dataplane/v1/workloads/train-x7k2p/training/"

func TestTrainingPointsPagesOnFromTheToken(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	mock.ExpectQuery(`WHERE workload_id = \$1 AND \(iteration, id\) > \(\$2, \$3\) ORDER BY iteration, id LIMIT \$4$`).
		WithArgs(sampleObject.uid, 2, 42, MaxTrainingPoints+1).WillReturnRows(sqlmock.NewRows(trainingPointColumns).
		AddRow(43, "wandb", 1, 3, "", at("2026-12-09T06:06:12Z"), []byte(`{"loss":2.3,"run_id":"r1"}`)))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, http.MethodGet, trainingPath+"points?limit=100000&continue="+trainingCursor{Iteration: 2, ID: 42}.encode(), "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var resp TrainingPoints
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Continue != "" {
		t.Fatalf("items = %+v, continue = %q; want one point and no next page", resp.Items, resp.Continue)
	}
	p := resp.Items[0]
	if p.Source != "wandb" || p.Serial != 1 || p.Node != "" || len(p.Metrics) != 1 || p.Metrics["loss"] != 2.3 {
		t.Errorf("point = %+v", p)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestTrainingPointsRefusesABadLimitOrToken(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	for _, q := range []string{"limit=0", "limit=x", "continue=!!!", "continue=" + trainingCursor{Iteration: 1}.encode()} {
		rec := send(t, a, http.MethodGet, trainingPath+"points?"+q, "", "")
		wantError(t, rec, http.StatusBadRequest, CodeInvalidArgument, "")
	}
}

func TestTrainingRoutesOfAnUnknownWorkload(t *testing.T) {
	for _, route := range []string{"metrics", "points"} {
		pg, mock := mockPostgres(t)
		mock.ExpectQuery(`FROM workload w WHERE w\.uid = \$1 OR`).WithArgs("train-x7k2p").WillReturnRows(sampleRows())
		a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
		wantError(t, send(t, a, http.MethodGet, trainingPath+route, "", ""), http.StatusNotFound, CodeNotFound, "")
	}
}

func TestTrainingMetricsOfAWorkloadWithoutPoints(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleObject.uid).
		WillReturnRows(sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, http.MethodGet, trainingPath+"metrics", "", "")
	var resp TrainingMetrics
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK || resp.Sources == nil || len(resp.Sources) != 0 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestTrainingMetricsCutsTheNames(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleObject.uid).WillReturnRows(
		sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
			AddRow("log", 1, 1, 1, at("2026-12-09T06:05:00Z"), at("2026-12-09T06:05:00Z")))
	names := sqlmock.NewRows([]string{"data_source", "key"})
	for i := 0; i <= MaxTrainingMetricNames; i++ {
		names.AddRow("log", "m")
	}
	mock.ExpectQuery(`^SELECT DISTINCT tp\.data_source`).WillReturnRows(names)
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	rec := send(t, a, http.MethodGet, trainingPath+"metrics", "", "")
	var resp TrainingMetrics
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated || len(resp.Sources[0].Metrics) != MaxTrainingMetricNames {
		t.Errorf("truncated = %v, %d names", resp.Truncated, len(resp.Sources[0].Metrics))
	}
}

func TestTrainingRoutesWhenPostgresFails(t *testing.T) {
	for _, tc := range []struct {
		route  string
		expect func(sqlmock.Sqlmock)
	}{
		{"metrics", func(m sqlmock.Sqlmock) { m.ExpectQuery(`^SELECT data_source`).WillReturnError(errors.New("down")) }},
		{"metrics", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
				AddRow("log", 1, 1, 1, at("2026-12-09T06:05:00Z"), at("2026-12-09T06:05:00Z")))
			m.ExpectQuery(`^SELECT DISTINCT`).WillReturnError(errors.New("down"))
		}},
		{"metrics", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sqlmock.NewRows([]string{"data_source"}).AddRow("log"))
		}},
		{"metrics", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
				AddRow("log", 1, 1, 1, at("2026-12-09T06:05:00Z"), at("2026-12-09T06:05:00Z")))
			m.ExpectQuery(`^SELECT DISTINCT`).WillReturnRows(sqlmock.NewRows([]string{"data_source"}).AddRow("log"))
		}},
		{"points", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM training_performance`).WillReturnError(errors.New("down"))
		}},
		{"points", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM training_performance`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
		}},
	} {
		pg, mock := mockPostgres(t)
		expectResolve(mock, "train-x7k2p")
		tc.expect(mock)
		a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
		if rec := send(t, a, http.MethodGet, trainingPath+tc.route, "", ""); rec.Code < 500 {
			t.Errorf("%s: status = %d, want a 5xx", tc.route, rec.Code)
		}
	}
}

func TestNumericMetricsKeepsNumbersOnly(t *testing.T) {
	got := numericMetrics([]byte(`{"a":1,"b":"x","c":null,"d":true,"e":[1],"f":1e400,"g":-0.5}`))
	if len(got) != 2 || got["a"] != 1 || got["g"] != -0.5 {
		t.Errorf("got %v", got)
	}
	for _, raw := range []string{``, `null`, `[1,2]`, `not json`} {
		if got := numericMetrics([]byte(raw)); got == nil || len(got) != 0 {
			t.Errorf("%q: got %v", raw, got)
		}
	}
}

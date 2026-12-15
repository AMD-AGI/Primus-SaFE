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
	expectTrainingRoot(mock)
	mock.ExpectQuery(`WHERE workload_id = u\.uid AND \(iteration, id\) > \(\$2, \$3\) ORDER BY iteration, id LIMIT \$4\) t\s+ORDER BY t\.iteration, t\.id LIMIT \$4$`).
		WithArgs(sampleTrainingUIDs, 2, 42, MaxTrainingPoints+1).WillReturnRows(sqlmock.NewRows(trainingPointColumns).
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

// order=desc pages from the newest iteration back, and its token pages on that way.
func TestTrainingPointsNewestFirst(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`WHERE workload_id = u\.uid AND lower\(data_source\) = lower\(\$2\) ORDER BY iteration DESC, id DESC LIMIT \$3\) t\s+ORDER BY t\.iteration DESC, t\.id DESC LIMIT \$3$`).
		WithArgs(sampleTrainingUIDs, "Log", 2).WillReturnRows(sqlmock.NewRows(trainingPointColumns).
		AddRow(43, "log", 0, 3, "", at("2026-12-09T06:06:12Z"), []byte(`{"loss":2.3}`)).
		AddRow(42, "log", 0, 2, "", at("2026-12-09T06:05:36Z"), []byte(`{"loss":2.4}`)))
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`AND \(iteration, id\) < \(\$2, \$3\) ORDER BY iteration DESC, id DESC LIMIT \$4\) t`).
		WithArgs(sampleTrainingUIDs, 3, 43, 2).WillReturnRows(sqlmock.NewRows(trainingPointColumns))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})

	rec := send(t, a, http.MethodGet, trainingPath+"points?order=desc&limit=1&source=Log", "", "")
	var resp TrainingPoints
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(resp.Items) != 1 || resp.Items[0].Iteration != 3 || resp.Continue == "" {
		t.Fatalf("items = %+v, continue = %q", resp.Items, resp.Continue)
	}
	rec = send(t, a, http.MethodGet, trainingPath+"points?order=desc&limit=1&continue="+resp.Continue, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// metrics= reads the points that carry one of the names and keeps only those in each; names=false
// skips the names query of /training/metrics.
func TestTrainingMetricFilterAndSourcesWithoutNames(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`WHERE workload_id = u\.uid AND jsonb_typeof\(performance\) = 'object' AND performance \?\| \$2::text\[\] ORDER BY iteration, id LIMIT \$3\) t`).
		WithArgs(sampleTrainingUIDs, `{"loss","lr"}`, DefaultTrainingPoints+1).WillReturnRows(sqlmock.NewRows(trainingPointColumns).
		AddRow(41, "log", 0, 1, "", at("2026-12-09T06:05:00Z"), []byte(`{"loss":2.4,"lr":0.1,"tflops":300}`)))
	expectResolve(mock, "train-x7k2p")
	expectTrainingRoot(mock)
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleTrainingUIDs).WillReturnRows(
		sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
			AddRow("log", 1, 1, 1, at("2026-12-09T06:05:00Z"), at("2026-12-09T06:05:00Z")))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})

	var points TrainingPoints
	rec := send(t, a, http.MethodGet, trainingPath+"points?metrics=loss,%20lr,", "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &points); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(points.Items) != 1 || len(points.Items[0].Metrics) != 2 || points.Items[0].Metrics["tflops"] != 0 {
		t.Errorf("metrics = %v", points.Items[0].Metrics)
	}
	var metrics TrainingMetrics
	rec = send(t, a, http.MethodGet, trainingPath+"metrics?names=false", "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &metrics); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(metrics.Sources) != 1 || len(metrics.Sources[0].Metrics) != 0 {
		t.Errorf("sources = %+v", metrics.Sources)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
	wantError(t, send(t, a, http.MethodGet, trainingPath+"metrics?names=maybe", "", ""), http.StatusBadRequest, CodeInvalidArgument, "")
}

func TestTrainingPointsRefusesABadLimitOrderOrToken(t *testing.T) {
	a := newTestAPI(t, testConfig(), Stores{})
	desc := trainingCursor{Iteration: 3, ID: 43, Desc: true}.encode()
	for _, q := range []string{"limit=0", "limit=x", "continue=!!!", "continue=" + trainingCursor{Iteration: 1}.encode(),
		"order=up", "continue=" + desc, "order=desc&continue=" + trainingCursor{Iteration: 3, ID: 43}.encode()} {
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
	expectTrainingRoot(mock)
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleTrainingUIDs).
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
	expectTrainingRoot(mock)
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleTrainingUIDs).WillReturnRows(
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
	sources := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}).
			AddRow("log", 1, 1, 1, at("2026-12-09T06:05:00Z"), at("2026-12-09T06:05:00Z"))
	}
	for _, tc := range []struct {
		route  string
		root   bool
		expect func(sqlmock.Sqlmock)
	}{
		{"metrics", false, func(m sqlmock.Sqlmock) { m.ExpectQuery(`root_uid`).WillReturnError(errors.New("down")) }},
		{"points", false, func(m sqlmock.Sqlmock) { m.ExpectQuery(`root_uid`).WillReturnError(errors.New("down")) }},
		{"metrics", true, func(m sqlmock.Sqlmock) { m.ExpectQuery(`^SELECT data_source`).WillReturnError(errors.New("down")) }},
		{"metrics", true, func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sources())
			m.ExpectQuery(`^SELECT DISTINCT`).WillReturnError(errors.New("down"))
		}},
		{"metrics", true, func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sqlmock.NewRows([]string{"data_source"}).AddRow("log"))
		}},
		{"metrics", true, func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`^SELECT data_source`).WillReturnRows(sources())
			m.ExpectQuery(`^SELECT DISTINCT`).WillReturnRows(sqlmock.NewRows([]string{"data_source"}).AddRow("log"))
		}},
		{"points", true, func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM training_performance`).WillReturnError(errors.New("down"))
		}},
		{"points", true, func(m sqlmock.Sqlmock) {
			m.ExpectQuery(`FROM training_performance`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
		}},
	} {
		pg, mock := mockPostgres(t)
		expectResolve(mock, "train-x7k2p")
		if tc.root {
			expectTrainingRoot(mock)
		}
		tc.expect(mock)
		a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
		if rec := send(t, a, http.MethodGet, trainingPath+tc.route, "", ""); rec.Code < 500 {
			t.Errorf("%s: status = %d, want a 5xx", tc.route, rec.Code)
		}
	}
}

// A workload without a row of its own (it was resolved by its SaFE id only) reads under its uid
// and SaFE uid.
func TestTrainingUIDsWithoutARow(t *testing.T) {
	pg, mock := mockPostgres(t)
	expectResolve(mock, "train-x7k2p")
	mock.ExpectQuery(`root_uid`).WithArgs(sampleObject.uid).WillReturnRows(sqlmock.NewRows([]string{"root"}))
	mock.ExpectQuery(`^SELECT data_source, COUNT\(\*\)`).WithArgs(sampleTrainingUIDs).
		WillReturnRows(sqlmock.NewRows([]string{"data_source", "count", "min", "max", "first", "last"}))
	a := newTestAPI(t, testConfig(), Stores{Postgres: pg})
	if rec := send(t, a, http.MethodGet, trainingPath+"metrics", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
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

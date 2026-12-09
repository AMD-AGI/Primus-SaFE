/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func vmServing(t *testing.T, status int, body string) *VMClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewVictoriaMetrics(VMConfig{URL: srv.URL + "/", Timeout: time.Second})
}

func TestRangeSeriesDropsSamplesThatAreNotReadings(t *testing.T) {
	vm := vmServing(t, http.StatusOK, `{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"node":"n1"},"values":[[1,"1.5"],[2,"NaN"],[3,"+Inf"],[4,"x"],[5,"2"]]}]}}`)
	got, err := vm.RangeSeries(context.Background(), "up", time.Unix(1, 0), time.Unix(5, 0), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Points) != 2 || got[0].Points[0].Value != 1.5 || got[0].Points[1].Time.Unix() != 5 {
		t.Errorf("series = %+v", got)
	}
}

func TestRangeSeriesFailuresNameTheStore(t *testing.T) {
	for _, vm := range []*VMClient{
		vmServing(t, http.StatusServiceUnavailable, "down"),
		vmServing(t, http.StatusOK, `{"status":"error","errorType":"timeout","error":"deadline"}`),
		vmServing(t, http.StatusOK, `not json`),
		nil,
	} {
		_, err := vm.RangeSeries(context.Background(), "up", time.Unix(1, 0), time.Unix(2, 0), 1)
		var se *Error
		if !errors.As(err, &se) || se.Store != VictoriaMetrics {
			t.Errorf("error = %v, want a victoriametrics *Error", err)
		}
	}
}

func TestForwardKeepsTheTimeoutUntilTheBodyIsRead(t *testing.T) {
	vm := vmServing(t, http.StatusTeapot, `{"answer":1}`)
	resp, err := vm.Forward(context.Background(), http.MethodGet, "/api/v1/query", "query=up", http.Header{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusTeapot || string(body) != `{"answer":1}` {
		t.Errorf("answer = %d %q %v", resp.StatusCode, body, err)
	}
}

func TestPostgresTimeoutIsAStoreTimeout(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT 1").WillDelayFor(time.Second).WillReturnRows(sqlmock.NewRows([]string{"x"}).AddRow(1))
	pg := NewPostgres(db, 20*time.Millisecond)
	err = pg.Do(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var x int
		return db.QueryRowContext(ctx, "SELECT 1").Scan(&x)
	})
	var se *Error
	if !errors.As(err, &se) || se.Store != Postgres || !se.Timeout {
		t.Errorf("error = %#v, want a postgres timeout", err)
	}
	if err := (*PostgresDB)(nil).Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("nil store: %v", err)
	}
}

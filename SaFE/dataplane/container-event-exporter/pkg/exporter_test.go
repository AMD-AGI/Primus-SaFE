/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"k8s.io/client-go/kubernetes/fake"
)

func testConfig() *Config {
	return &Config{
		Server:    ServerConfig{Port: 0},
		Buffer:    BufferConfig{MaxSize: 10, FlushInterval: 3600},
		Retention: RetentionConfig{MaxAgeDays: 30, IntervalMinutes: 60},
	}
}

func TestNewExporterFailsWithoutADatabase(t *testing.T) {
	cfg := testConfig()
	cfg.Database = DatabaseConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "d", SSLMode: "disable"}
	if _, err := NewExporter(cfg); err == nil {
		t.Fatal("NewExporter succeeded without a database")
	}
}

func get(e *Exporter, path string) (int, string) {
	rec := httptest.NewRecorder()
	e.server.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestExporterIsLiveAtOnceAndReadyAfterTheInitialList(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	if code, body := get(e, "/healthz"); code != http.StatusOK || body != "ok" {
		t.Errorf("/healthz = %d %q", code, body)
	}
	if code, _ := get(e, "/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before the initial list = %d, want 503", code)
	}
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := get(e, "/readyz"); code != http.StatusOK || body != "ok" {
		t.Errorf("/readyz after the initial list = %d %q", code, body)
	}
	waitFor(t, "the first retention pass", func() bool { return mock.ExpectationsWereMet() == nil })
	mock.ExpectClose()
	e.Stop()
}

func TestExporterFlushRetriesAFailedBatch(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	mock.ExpectExec(`INSERT INTO container_event`).WithArgs(anyArgs(len(eventColumns))...).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO container_event`).WillReturnError(errors.New("connection reset"))
	mock.ExpectExec(`INSERT INTO container_event`).WithArgs(anyArgs(2 * len(eventColumns))...).WillReturnResult(sqlmock.NewResult(0, 2))

	e.watcher.handleEvent(event("team", "a", "BackOff"))
	e.watcher.Flush()
	e.watcher.handleEvent(event("team", "b", "BackOff"))
	e.watcher.Flush()
	// b failed and is written again with c.
	e.watcher.handleEvent(event("team", "c", "BackOff"))
	e.watcher.Flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestExporterStopWritesTheBufferBeforeClosingTheDatabase(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnResult(sqlmock.NewResult(0, 2))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first retention pass", func() bool { return mock.ExpectationsWereMet() == nil })

	e.watcher.handleEvent(event("team", "a", "BackOff"))
	mock.ExpectExec(`INSERT INTO container_event`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectClose()
	e.Stop()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
func TestExporterStartFailsWhenTheSchemaCannotBeCreated(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnError(errors.New("permission denied"))
	if err := e.Start(context.Background()); err == nil {
		t.Error("Start went on without the schema")
	}
}

func TestRetentionPassLogsAFailedDeleteAndStopsWithTheContext(t *testing.T) {
	s, mock := mockStore(t)
	cfg := testConfig()
	cfg.Retention.IntervalMinutes = 0
	e := newExporter(cfg, s, fake.NewClientset())
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnError(errors.New("lock timeout"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.runRetention(ctx)
		close(done)
	}()
	waitFor(t, "the retention pass", func() bool { return mock.ExpectationsWereMet() == nil })
	cancel()
	<-done
}

func TestRetentionDisabledDeletesNothing(t *testing.T) {
	s, mock := mockStore(t)
	cfg := testConfig()
	cfg.Retention.MaxAgeDays = 0
	newExporter(cfg, s, fake.NewClientset()).runRetention(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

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

func TestExporterHealthEndpoints(t *testing.T) {
	s, _ := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		e.server.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Errorf("%s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

func TestExporterFlushWritesTheBufferedEvents(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	mock.ExpectExec(`INSERT INTO container_event`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`INSERT INTO container_event`).WillReturnError(errors.New("connection reset"))

	e.watcher.handleEvent(event("team", "a", "BackOff"))
	e.watcher.Flush()
	// A failed write is logged; the watcher goes on.
	e.watcher.handleEvent(event("team", "b", "BackOff"))
	e.watcher.Flush()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestExporterStartAndStop(t *testing.T) {
	s, mock := mockStore(t)
	e := newExporter(testConfig(), s, fake.NewClientset())
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnResult(sqlmock.NewResult(0, 2))

	ctx, cancel := context.WithCancel(context.Background())
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first retention pass", func() bool { return mock.ExpectationsWereMet() == nil })
	cancel()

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

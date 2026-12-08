/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func mockStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Store{db: db}, mock
}

func anyArgs(n int) []driver.Value {
	args := make([]driver.Value, n)
	for i := range args {
		args[i] = sqlmock.AnyArg()
	}
	return args
}

func TestNewStoreFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	_, err := NewStore(DatabaseConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "d", SSLMode: "disable"})
	if err == nil {
		t.Fatal("NewStore succeeded without a database")
	}
}

func TestEnsureSchema(t *testing.T) {
	s, mock := mockStore(t)
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS container_event`).WillReturnError(errors.New("permission denied"))
	if err := s.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSchema(context.Background()); err == nil {
		t.Error("EnsureSchema hid the database error")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestBatchInsertWritesOneRowPerEvent(t *testing.T) {
	s, mock := mockStore(t)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Two states of one event become one row of the statement.
	mock.ExpectExec(`INSERT INTO container_event \(event_uid,namespace,.*\) VALUES \(\$1,.*\$16\) ON CONFLICT \(event_uid\) DO UPDATE`).
		WithArgs(anyArgs(len(eventColumns))...).WillReturnResult(sqlmock.NewResult(0, 1))
	// An event without a uid is written with a NULL uid.
	mock.ExpectExec(`INSERT INTO container_event`).
		WithArgs(append([]driver.Value{nil}, anyArgs(len(eventColumns)-1)...)...).WillReturnResult(sqlmock.NewResult(0, 1))

	if err := s.BatchInsert(context.Background(), []ContainerEvent{
		{EventUID: "ev-1", Namespace: "team", Count: 1, FirstTimestamp: t0, LastTimestamp: t0},
		{EventUID: "ev-1", Namespace: "team", Count: 2, FirstTimestamp: t0, LastTimestamp: t0.Add(time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.BatchInsert(context.Background(), []ContainerEvent{{Namespace: "team", FirstTimestamp: t0, LastTimestamp: t0}}); err != nil {
		t.Fatal(err)
	}
	if err := s.BatchInsert(context.Background(), nil); err != nil {
		t.Errorf("an empty batch: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestBatchInsertSplitsStatementsAtTheParameterLimit(t *testing.T) {
	if rowsPerStatement*len(eventColumns) > 65535 || (rowsPerStatement+1)*len(eventColumns) <= 65535 {
		t.Errorf("rowsPerStatement = %d is not the largest batch under 65535 parameters", rowsPerStatement)
	}
	s, mock := mockStore(t)
	defer func(n int) { rowsPerStatement = n }(rowsPerStatement)
	rowsPerStatement = 2
	mock.ExpectExec(`INSERT INTO container_event`).WithArgs(anyArgs(2 * len(eventColumns))...).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`INSERT INTO container_event`).WithArgs(anyArgs(2 * len(eventColumns))...).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`INSERT INTO container_event`).WithArgs(anyArgs(len(eventColumns))...).WillReturnError(errors.New("disk full"))
	var events []ContainerEvent
	for _, uid := range []string{"a", "b", "c", "d", "e"} {
		events = append(events, ContainerEvent{EventUID: uid})
	}
	if err := s.BatchInsert(context.Background(), events); err == nil {
		t.Error("the failed third statement was not reported")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestBatchInsertReturnsTheDatabaseError(t *testing.T) {
	s, mock := mockStore(t)
	mock.ExpectExec(`INSERT INTO container_event`).WillReturnError(errors.New("connection reset"))
	if err := s.BatchInsert(context.Background(), []ContainerEvent{{EventUID: "ev-1"}}); err == nil {
		t.Error("BatchInsert hid the database error")
	}
}

func TestDeleteOlderThanDeletesInBatchesUntilAShortOne(t *testing.T) {
	s, mock := mockStore(t)
	cutoff := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	del := `DELETE FROM container_event WHERE id IN \(\s*SELECT id FROM container_event WHERE last_timestamp < \$1 LIMIT \$2\)`
	mock.ExpectExec(del).WithArgs(cutoff, retentionBatch).WillReturnResult(sqlmock.NewResult(0, retentionBatch))
	mock.ExpectExec(del).WithArgs(cutoff, retentionBatch).WillReturnResult(sqlmock.NewResult(0, 3))
	n, err := s.DeleteOlderThan(context.Background(), cutoff)
	if err != nil || n != retentionBatch+3 {
		t.Errorf("deleted %d, %v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestDeleteOlderThanStopsAtAnError(t *testing.T) {
	s, mock := mockStore(t)
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnResult(sqlmock.NewResult(0, retentionBatch))
	mock.ExpectExec(`DELETE FROM container_event`).WillReturnError(errors.New("lock timeout"))
	n, err := s.DeleteOlderThan(context.Background(), time.Now())
	if err == nil || n != retentionBatch {
		t.Errorf("deleted %d, %v; want the first batch and the error", n, err)
	}

	mock.ExpectExec(`DELETE FROM container_event`).WillReturnResult(sqlmock.NewErrorResult(errors.New("no rows affected")))
	if _, err := s.DeleteOlderThan(context.Background(), time.Now()); err == nil {
		t.Error("DeleteOlderThan hid the RowsAffected error")
	}
}

func TestStoreClose(t *testing.T) {
	s, mock := mockStore(t)
	mock.ExpectClose()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

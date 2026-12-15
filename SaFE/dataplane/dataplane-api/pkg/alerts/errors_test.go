/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

var errDown = errors.New("connection refused")

func mockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, mock
}

// Every store call returns the database's error.
func TestStoreReturnsTheDatabasesErrors(t *testing.T) {
	db, mock := mockDB(t)
	mock.MatchExpectationsInOrder(false)
	s := &store{db: db}
	ctx := context.Background()
	mock.ExpectExec(`UPDATE alert_events SET status = 'resolved'`).WillReturnError(errDown)
	mock.ExpectQuery(`last_seen < NOW\(\)`).WillReturnError(errDown)
	mock.ExpectExec(`DELETE FROM alert_events`).WillReturnError(errDown)
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnError(errDown)
	mock.ExpectQuery(`WHERE e.fingerprint = \$1`).WillReturnError(errDown)
	mock.ExpectQuery(`FROM workload w WHERE w.uid = ANY`).WillReturnError(errDown)
	mock.ExpectQuery(`r.instance_id = \$1`).WillReturnError(errDown)

	if _, err := s.resolve(ctx, "fp"); !errors.Is(err, errDown) {
		t.Errorf("resolve: %v", err)
	}
	if _, err := s.resolveStale(ctx, time.Minute); !errors.Is(err, errDown) {
		t.Errorf("resolveStale: %v", err)
	}
	if _, err := s.deleteOld(ctx, time.Hour, 10); !errors.Is(err, errDown) {
		t.Errorf("deleteOld: %v", err)
	}
	if _, err := s.current(ctx, time.Hour); !errors.Is(err, errDown) {
		t.Errorf("current: %v", err)
	}
	if _, err := s.record(ctx, "fp"); !errors.Is(err, errDown) {
		t.Errorf("record: %v", err)
	}
	if _, err := s.workloads(ctx, []string{"w"}); !errors.Is(err, errDown) {
		t.Errorf("workloads: %v", err)
	}
	if _, err := s.podWorkload(ctx, "pod-1", "", ""); !errors.Is(err, errDown) {
		t.Errorf("podWorkload: %v", err)
	}
	if uid, err := s.podWorkload(ctx, "", "", "p"); uid != "" || err != nil {
		t.Errorf("podWorkload without a key: %q, %v", uid, err)
	}
	if out, err := s.workloads(ctx, nil); len(out) != 0 || err != nil {
		t.Errorf("workloads of none: %v, %v", out, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// fire gives up on each step that fails, and inserts when no row is firing.
func TestFireFailures(t *testing.T) {
	ev := &Event{AlertName: "A", Fingerprint: "fp", Severity: "warning", Status: "firing", Source: SourceMetric}
	for name, expect := range map[string]func(sqlmock.Sqlmock){
		"lock": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectExec(`pg_advisory_xact_lock`).WillReturnError(errDown)
			m.ExpectRollback()
		},
		"update": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnError(errDown)
			m.ExpectRollback()
		},
		"insert": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnRows(sqlmock.NewRows([]string{"prev", "last_seen"}))
			m.ExpectQuery(`INSERT INTO alert_events`).WillReturnError(errDown)
			m.ExpectRollback()
		},
		"commit": func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnRows(sqlmock.NewRows([]string{"prev", "last_seen"}).AddRow(time.Now(), time.Now()))
			m.ExpectCommit().WillReturnError(errDown)
		},
	} {
		db, mock := mockDB(t)
		expect(mock)
		if _, err := (&store{db: db}).fire(context.Background(), ev); !errors.Is(err, errDown) {
			t.Errorf("%s: %v", name, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A sweep whose steps fail counts an error and keeps going.
func TestSweepCountsFailures(t *testing.T) {
	db, mock := mockDB(t)
	mock.ExpectQuery(`last_seen < NOW\(\)`).WillReturnError(errDown)
	mock.ExpectExec(`DELETE FROM alert_events`).WillReturnError(errDown)
	m, _ := newTestModule(t, testConfig(), db)
	m.sweep(context.Background())
	equal(t, testutil.ToFloat64(m.metrics.sweepErrors), 1.0, "sweep errors")
	equal(t, m.retentionRan.IsZero(), true, "retention marked as run")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A write that fails is retried maxWriteRetries times, then left to the next sweep.
func TestProcessNextRetriesThenGivesUp(t *testing.T) {
	db, mock := mockDB(t)
	for range maxWriteRetries + 1 {
		mock.ExpectQuery(`WHERE e.fingerprint = \$1`).WithArgs("fp").WillReturnError(errDown)
	}
	m, _ := newTestModule(t, testConfig(), db)
	m.queue.Add("fp")
	for range maxWriteRetries + 1 {
		if !m.processNext(context.Background()) {
			t.Fatal("the queue shut down")
		}
	}
	equal(t, m.queue.Len(), 0, "queued")
	equal(t, m.queue.NumRequeues("fp"), 0, "requeues after giving up")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
	m.queue.ShutDown()
	equal(t, m.processNext(context.Background()), false, "after shutdown")
}

func TestReconcileReturnsTheStoresError(t *testing.T) {
	db, mock := mockDB(t)
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnError(errDown)
	m, _ := newTestModule(t, testConfig(), db)
	if err := m.reconcile(context.Background()); !errors.Is(err, errDown) {
		t.Errorf("reconcile: %v", err)
	}
}

func recordRows(r *record) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "alert_name", "severity", "status", "source", "workload_id", "node_name", "fingerprint",
		"message", "labels", "annotations", "fired_at", "resolved_at", "last_seen", "count"}).
		AddRow(r.ID, r.AlertName, r.Severity, r.Status, r.Source, r.WorkloadID, r.NodeName, r.Fingerprint, r.Message,
			[]byte(`{"node":"n1"}`), nil, r.FiredAt, nil, r.LastSeen, r.count)
}

// Writes the kube-apiserver refuses fail the reconcile, and the objects are left for the next one.
func TestReconcileReportsFailedWrites(t *testing.T) {
	db, mock := mockDB(t)
	now := time.Now()
	r := &record{Event: Event{ID: 1, AlertName: "A", Severity: "warning", Status: "firing", Source: SourceMetric, NodeName: "n1",
		Fingerprint: "fp-a", FiredAt: now, LastSeen: now}, count: 1}
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnRows(recordRows(r))
	m, amd := newTestModule(t, testConfig(), db)
	stale := &amdv1.Alert{ObjectMeta: metav1.ObjectMeta{Name: "alert-gone", Namespace: testNamespace,
		Labels: map[string]string{managedByLabel: FieldManager}}}
	if err := m.factory.Amd().V1().Alerts().Informer().GetIndexer().Add(stale); err != nil {
		t.Fatal(err)
	}
	amd.PrependReactor("*", "alerts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	err := m.reconcile(context.Background())
	if err == nil || err.Error() != "2 object writes failed" {
		t.Errorf("reconcile: %v", err)
	}
	equal(t, testutil.ToFloat64(m.metrics.objectWrites.WithLabelValues("apply", "error")), 1.0, "failed applies")
	equal(t, testutil.ToFloat64(m.metrics.objectWrites.WithLabelValues("delete", "error")), 1.0, "failed deletes")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

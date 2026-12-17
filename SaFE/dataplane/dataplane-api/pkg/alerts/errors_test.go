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

	if _, err := s.resolve(ctx, "fp", SourceMetric, time.Time{}, time.Minute); !errors.Is(err, errDown) {
		t.Errorf("resolve: %v", err)
	}
	if _, err := s.resolveStale(ctx, time.Minute); !errors.Is(err, errDown) {
		t.Errorf("resolveStale: %v", err)
	}
	if _, err := s.deleteOld(ctx, time.Hour, 10); !errors.Is(err, errDown) {
		t.Errorf("deleteOld: %v", err)
	}
	if _, err := s.current(ctx, time.Hour, 10); !errors.Is(err, errDown) {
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

// fire gives up on each step that fails, inserts when no row is firing, and refuses an alert that
// fires from another source.
func TestFireFailures(t *testing.T) {
	ev := &Event{AlertName: "A", Fingerprint: "fp", Severity: "warning", Status: "firing", Source: SourceMetric}
	locked := func(m sqlmock.Sqlmock) {
		m.ExpectBegin()
		m.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	noSource := func(m sqlmock.Sqlmock) {
		locked(m)
		m.ExpectQuery(`SELECT COALESCE\(source, ''\)`).WillReturnRows(sqlmock.NewRows([]string{"source"}))
	}
	for name, tc := range map[string]struct {
		expect func(sqlmock.Sqlmock)
		want   error
	}{
		"lock": {func(m sqlmock.Sqlmock) {
			m.ExpectBegin()
			m.ExpectExec(`pg_advisory_xact_lock`).WillReturnError(errDown)
			m.ExpectRollback()
		}, errDown},
		"source": {func(m sqlmock.Sqlmock) {
			locked(m)
			m.ExpectQuery(`SELECT COALESCE\(source, ''\)`).WillReturnError(errDown)
			m.ExpectRollback()
		}, errDown},
		"another source": {func(m sqlmock.Sqlmock) {
			locked(m)
			m.ExpectQuery(`SELECT COALESCE\(source, ''\)`).WillReturnRows(sqlmock.NewRows([]string{"source"}).AddRow(SourceAgent))
			m.ExpectRollback()
		}, errRejected},
		"update": {func(m sqlmock.Sqlmock) {
			noSource(m)
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnError(errDown)
			m.ExpectRollback()
		}, errDown},
		"insert": {func(m sqlmock.Sqlmock) {
			noSource(m)
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnRows(sqlmock.NewRows([]string{"prev", "last_seen"}))
			m.ExpectQuery(`INSERT INTO alert_events`).WillReturnError(errDown)
			m.ExpectRollback()
		}, errDown},
		"commit": {func(m sqlmock.Sqlmock) {
			noSource(m)
			m.ExpectQuery(`UPDATE alert_events e`).WillReturnRows(sqlmock.NewRows([]string{"prev", "last_seen"}).AddRow(time.Now(), time.Now()))
			m.ExpectCommit().WillReturnError(errDown)
		}, errDown},
	} {
		db, mock := mockDB(t)
		tc.expect(mock)
		if _, err := (&store{db: db}).fire(context.Background(), ev); !errors.Is(err, tc.want) {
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

// The sweep writes an object from the row as it is when it writes it: an alert that resolved after the
// sweep read the rows is written resolved, not firing over a newer write; one whose row went is not
// written. An object that already is its row is not read again.
func TestReconcileWritesFromTheRowAsItIsNow(t *testing.T) {
	db, mock := mockDB(t)
	mock.MatchExpectationsInOrder(false)
	now := time.Now().UTC().Truncate(time.Second)
	firing := func(fp string) *record {
		return &record{Event: Event{ID: 1, AlertName: fp, Severity: "warning", Status: "firing", Source: SourceMetric, NodeName: "n1",
			Fingerprint: fp, Labels: map[string]string{"node": "n1"}, FiredAt: now, LastSeen: now}, count: 1}
	}
	columns := []string{"id", "alert_name", "severity", "status", "source", "workload_id", "node_name", "fingerprint",
		"message", "labels", "annotations", "fired_at", "resolved_at", "last_seen", "count"}
	all := sqlmock.NewRows(columns)
	for _, fp := range []string{"fp-resolved", "fp-gone", "fp-same"} {
		r := firing(fp)
		all.AddRow(r.ID, r.AlertName, r.Severity, r.Status, r.Source, r.WorkloadID, r.NodeName, r.Fingerprint, r.Message,
			[]byte(`{"node":"n1"}`), nil, r.FiredAt, nil, r.LastSeen, r.count)
	}
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnRows(all)
	mock.ExpectQuery(`WHERE e.fingerprint = \$1`).WithArgs("fp-resolved").WillReturnRows(sqlmock.NewRows(columns).
		AddRow(1, "fp-resolved", "warning", "resolved", SourceMetric, "", "n1", "fp-resolved", "", []byte(`{"node":"n1"}`), nil, now, now, now, 1))
	mock.ExpectQuery(`WHERE e.fingerprint = \$1`).WithArgs("fp-gone").WillReturnRows(sqlmock.NewRows(columns))
	m, amd := newTestModule(t, testConfig(), db)
	same := m.object(firing("fp-same"), nil)
	if err := m.factory.Amd().V1().Alerts().Informer().GetIndexer().Add(same); err != nil {
		t.Fatal(err)
	}
	if _, err := amd.AmdV1().Alerts(testNamespace).Create(context.Background(), same, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := amd.AmdV1().Alerts(testNamespace).Get(context.Background(), amdv1.AlertName("fp-resolved"), metav1.GetOptions{})
	if err != nil || got.Status.State != "resolved" {
		t.Errorf("the alert that resolved meanwhile: %+v, %v", got, err)
	}
	if _, err := amd.AmdV1().Alerts(testNamespace).Get(context.Background(), amdv1.AlertName("fp-gone"), metav1.GetOptions{}); err == nil {
		t.Error("an object written for an alert whose row went")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// An object whose name another alert's fingerprint holds, the first 16 hex digits being the same, is
// not written over.
func TestApplyRefusesTheObjectOfAnotherAlert(t *testing.T) {
	m, _ := newTestModule(t, testConfig(), nil)
	existing := &amdv1.Alert{ObjectMeta: metav1.ObjectMeta{Name: "alert-0123456789abcdef"}, Status: amdv1.AlertStatus{Fingerprint: "0123456789abcdef-one"}}
	obj := &amdv1.Alert{ObjectMeta: metav1.ObjectMeta{Name: "alert-0123456789abcdef"}, Status: amdv1.AlertStatus{Fingerprint: "0123456789abcdef-two"}}
	if err := m.applyIfChanged(context.Background(), existing, obj); !errors.Is(err, errNameTaken) {
		t.Errorf("apply: %v", err)
	}
}

// A sweep whose other statements fail on the database holds the stale alerts back as well, so a replica
// no report reaches during an outage does not resolve every firing alert as the database returns.
func TestASweepsDatabaseFailuresHoldTheStaleAlertsBack(t *testing.T) {
	db, mock := mockDB(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectExec(`DELETE FROM alert_events`).WillReturnError(errDown)
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnError(errDown)
	m, _ := newTestModule(t, testConfig(), db)
	now := time.Now()
	m.now = func() time.Time { return now }
	m.recordingSince = now.Add(-time.Minute)
	m.started = now
	m.sweep(context.Background())
	equal(t, m.mayResolveStale(), false, "after a sweep whose delete failed")
	if err := m.factory.Amd().V1().Alerts().Informer().GetIndexer().Add(&amdv1.Alert{}); err != nil {
		t.Fatal(err)
	}
	m.synced = func() bool { return true }
	m.recordingSince = now.Add(-time.Minute)
	if err := m.reconcile(context.Background()); !errors.Is(err, errDown) {
		t.Fatalf("reconcile: %v", err)
	}
	equal(t, m.mayResolveStale(), false, "after a reconcile whose read failed")
}

// While the informer has not synced the objects wait; past informerSyncGrace the sweep counts as failed.
func TestSweepFailsWhileTheInformerDoesNotSync(t *testing.T) {
	db, mock := mockDB(t)
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`last_seen < NOW\(\)`).WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}))
	mock.ExpectQuery(`last_seen < NOW\(\)`).WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}))
	mock.ExpectExec(`DELETE FROM alert_events`).WillReturnResult(sqlmock.NewResult(0, 0))
	m, _ := newTestModule(t, testConfig(), db)
	now := time.Now()
	m.now = func() time.Time { return now }
	m.started = now
	m.recordingSince = now.Add(-time.Hour)
	m.sweep(context.Background())
	equal(t, testutil.ToFloat64(m.metrics.sweepErrors), 0.0, "sweep errors within the grace")
	m.started = now.Add(-informerSyncGrace)
	m.sweep(context.Background())
	equal(t, testutil.ToFloat64(m.metrics.sweepErrors), 1.0, "sweep errors past the grace")
}

// Writes the kube-apiserver refuses fail the reconcile, and the objects are left for the next one.
func TestReconcileReportsFailedWrites(t *testing.T) {
	db, mock := mockDB(t)
	now := time.Now()
	r := &record{Event: Event{ID: 1, AlertName: "A", Severity: "warning", Status: "firing", Source: SourceMetric, NodeName: "n1",
		Fingerprint: "fp-a", FiredAt: now, LastSeen: now}, count: 1}
	mock.ExpectQuery(`SELECT DISTINCT ON`).WillReturnRows(recordRows(r))
	mock.ExpectQuery(`WHERE e.fingerprint = \$1`).WithArgs("fp-a").WillReturnRows(recordRows(r))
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

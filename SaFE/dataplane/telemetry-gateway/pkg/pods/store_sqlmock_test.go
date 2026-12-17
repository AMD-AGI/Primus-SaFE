/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

func mockStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewStore(db), mock
}

// textArray matches a pq text array argument.
type textArray []string

func (a textArray) Match(v driver.Value) bool {
	want, _ := pq.Array([]string(a)).Value()
	return v == want
}

func chainRows(rows ...AncestorRow) *sqlmock.Rows {
	out := sqlmock.NewRows([]string{"uid", "name", "namespace", "user_name", "kind"})
	for _, r := range rows {
		out.AddRow(r.UID, r.Name, r.Namespace, r.User, r.Kind)
	}
	return out
}

// A Pod of a workload with a stored parent: the workload is written, its chain
// read, the owner hung below the workload and rooted at the chain's root, the
// instance written and linked to the owner and every workload of the chain.
func TestWriteRecordsThePodInOneTransaction(t *testing.T) {
	s, mock := mockStore(t)
	d := Derive(safePod(), pytorchChain(), tGPU, now)
	start := t0.Add(time.Minute)

	mock.ExpectBegin()
	mock.ExpectExec(upsertSafeWorkloadSQL).WithArgs("wl-uid-1", "PyTorchJob", "train-abc", "team-a", "alice").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(safeChainSQL).WithArgs("wl-uid-1").WillReturnRows(chainRows(
		AncestorRow{UID: "wl-uid-1", Name: "train-abc"}, AncestorRow{UID: "root-1", Name: "campaign", Kind: "Workload"}))
	mock.ExpectExec(upsertOwnerSQL).WithArgs("pj-1", "PyTorchJob", "train-abc", "team-a", "wl-uid-1", "root-1", "alice",
		`{"owner":"label","primus-safe.workload.id":"train-abc","primus-safe.workload.uid":"wl-uid-1"}`, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertInstanceSQL).WithArgs("pod-1", "train-abc-master-0", "team-a", "PyTorchJob", "pj-1", "alice",
		"train:2", "RUNNING", "node-a", int64(8), "bash -c python train.py", start, nil, nil,
		`{"owner":"label","primus-safe.workload.id":"train-abc","primus-safe.workload.uid":"wl-uid-1"}`, nil, "192.0.2.7", t0,
		`[{"name":"sidecar","image":"sidecar:1"},{"name":"pytorch","image":"train:2"}]`, `{"role":"master"}`, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertReferencesSQL).WithArgs("pod-1", textArray{"pj-1", "wl-uid-1", "root-1"}).
		WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()

	chain, err := s.Write(context.Background(), &d)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 2 || chain[1].UID != "root-1" {
		t.Errorf("chain = %+v", chain)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// A Pod that carries only its workload's name finds the workload by name in
// its workspace; one whose name is not found is rooted at its top owner.
func TestWriteFindsAWorkloadByName(t *testing.T) {
	s, mock := mockStore(t)
	pod := safePod()
	delete(pod.Labels, WorkloadUIDLabel)
	d := Derive(pod, pytorchChain(), tGPU, now)

	mock.ExpectBegin()
	mock.ExpectQuery(workloadByNameSQL).WithArgs("train-abc", "team-a").
		WillReturnRows(sqlmock.NewRows([]string{"uid"}).AddRow("wl-uid-9"))
	mock.ExpectExec(upsertSafeWorkloadSQL).WithArgs("wl-uid-9", "PyTorchJob", "train-abc", "team-a", "alice").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(safeChainSQL).WithArgs("wl-uid-9").WillReturnRows(chainRows(AncestorRow{UID: "wl-uid-9"}))
	mock.ExpectExec(upsertOwnerSQL).WithArgs("pj-1", "PyTorchJob", "train-abc", "team-a", "wl-uid-9", "wl-uid-9", "alice",
		sqlmock.AnyArg(), nil).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertInstanceSQL).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertReferencesSQL).WithArgs("pod-1", textArray{"pj-1", "wl-uid-9"}).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	if _, err := s.Write(context.Background(), &d); err != nil || d.Workload.UID != "wl-uid-9" {
		t.Fatalf("uid %q, %v", d.Workload.UID, err)
	}

	d = Derive(pod, pytorchChain(), tGPU, now)
	mock.ExpectBegin()
	mock.ExpectQuery(workloadByNameSQL).WithArgs("train-abc", "team-a").WillReturnRows(sqlmock.NewRows([]string{"uid"}))
	mock.ExpectExec(upsertOwnerSQL).WithArgs("pj-1", "PyTorchJob", "train-abc", "team-a", "", "pj-1", "alice",
		sqlmock.AnyArg(), nil).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertInstanceSQL).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertReferencesSQL).WithArgs("pod-1", textArray{"pj-1"}).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if chain, err := s.Write(context.Background(), &d); err != nil || chain != nil || d.Workload.UID != "" {
		t.Fatalf("chain %+v uid %q, %v", chain, d.Workload.UID, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestWriteRollsBackOnAFailure(t *testing.T) {
	s, mock := mockStore(t)
	d := Derive(safePod(), pytorchChain(), tGPU, now)
	mock.ExpectBegin()
	mock.ExpectExec(upsertSafeWorkloadSQL).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(safeChainSQL).WillReturnRows(chainRows(AncestorRow{UID: "wl-uid-1"}))
	mock.ExpectExec(upsertOwnerSQL).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(upsertInstanceSQL).WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()
	if _, err := s.Write(context.Background(), &d); err == nil {
		t.Fatal("Write hid the failure")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestCloseAndCloseMissing(t *testing.T) {
	s, mock := mockStore(t)
	end := t0.Add(time.Hour)
	mock.ExpectExec(closeInstanceSQL).WithArgs("pod-1", end).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(closeMissingSQL).WithArgs(textArray{"pod-2", "pod-3"}).WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectExec(closeMissingSQL).WithArgs(textArray{}).WillReturnResult(sqlmock.NewResult(0, 0))
	if err := s.Close(context.Background(), "pod-1", end); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CloseMissing(context.Background(), []string{"pod-2", "pod-3"}); err != nil || n != 4 {
		t.Errorf("closed %d, %v", n, err)
	}
	if _, err := s.CloseMissing(context.Background(), nil); err != nil {
		t.Error(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// setColumns is the columns an upsert's ON CONFLICT clause writes.
func setColumns(stmt string) map[string]string {
	_, set, _ := strings.Cut(stmt, "DO UPDATE SET")
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*(\w+)\s*=\s*(.+?),?$`).FindAllStringSubmatch(set, -1) {
		out[m[1]] = strings.TrimSpace(m[2])
	}
	return out
}

// The upsert of the workload SaFE's push also writes: the kind of a pushed row
// (kind 'Workload' or origin 'primus-safe') is kept, since robust-api tells its
// rows by it, and the Pod's kind is written into any other; the Pod's name,
// workspace and user win; nothing only the push has is written, so it fills
// the display name (in labels) and the requested GPUs.
func TestTheWorkloadUpsertLeavesThePushsFieldsAlone(t *testing.T) {
	set := setColumns(upsertSafeWorkloadSQL)
	if len(set) != 7 {
		t.Fatalf("parsed %d columns: %v", len(set), set)
	}
	for col, want := range map[string]string{
		"kind": "CASE WHEN workload.kind = 'Workload' OR workload.origin = 'primus-safe' THEN workload.kind " +
			"ELSE COALESCE(NULLIF(EXCLUDED.kind, ''), workload.kind) END",
		"name":      "COALESCE(NULLIF(EXCLUDED.name, ''), workload.name)",
		"namespace": "COALESCE(NULLIF(EXCLUDED.namespace, ''), workload.namespace)",
		"user_name": "COALESCE(NULLIF(EXCLUDED.user_name, ''), workload.user_name)",
	} {
		if set[col] != want {
			t.Errorf("%s = %q, want %q", col, set[col], want)
		}
	}
	for _, col := range []string{"labels", "annotations", "gpu_request", "phase", "end_at", "origin", "sync_version",
		"created_at", "parent_uid", "deleted_at"} {
		if v, ok := set[col]; ok {
			t.Errorf("the Pod side writes %s = %s", col, v)
		}
	}
	insert, _, _ := strings.Cut(upsertSafeWorkloadSQL, "ON CONFLICT")
	for _, col := range []string{"labels", "gpu_request", "phase"} {
		if strings.Contains(insert, col) {
			t.Errorf("the insert writes %s", col)
		}
	}
}

// The instance upsert keeps workload-manager's rules: the state is always the
// Pod's, the creation time is written only with the row, and nothing empty
// overwrites a stored value.
func TestTheInstanceUpsertRules(t *testing.T) {
	set := setColumns(upsertInstanceSQL)
	if len(set) != 19 {
		t.Fatalf("parsed %d columns: %v", len(set), set)
	}
	if set["state"] != "EXCLUDED.state" {
		t.Errorf("state = %q", set["state"])
	}
	if _, ok := set["created_at"]; ok {
		t.Error("created_at is overwritten")
	}
	for col, v := range set {
		if col == "state" || col == "updated_at" {
			continue
		}
		if !strings.Contains(v, "workload_instances."+col) {
			t.Errorf("%s = %s can overwrite a stored value with nothing", col, v)
		}
	}
}

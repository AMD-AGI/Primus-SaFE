/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

var errDown = errors.New("connection reset")

// Every statement of a write that fails fails the write and rolls it back, naming what it was writing.
func TestWriteFailsAtEachStatement(t *testing.T) {
	type step func(mock sqlmock.Sqlmock, fail bool)
	begin := func(mock sqlmock.Sqlmock, fail bool) {
		if fail {
			mock.ExpectBegin().WillReturnError(errDown)
			return
		}
		mock.ExpectBegin()
	}
	exec := func(stmt string) step {
		return func(mock sqlmock.Sqlmock, fail bool) {
			e := mock.ExpectExec(stmt)
			if fail {
				e.WillReturnError(errDown)
				return
			}
			e.WillReturnResult(sqlmock.NewResult(0, 1))
		}
	}
	byName := func(mock sqlmock.Sqlmock, fail bool) {
		q := mock.ExpectQuery(workloadByNameSQL)
		if fail {
			q.WillReturnError(errDown)
			return
		}
		q.WillReturnRows(sqlmock.NewRows([]string{"uid"}).AddRow("wl-uid-1"))
	}
	chain := func(mock sqlmock.Sqlmock, fail bool) {
		q := mock.ExpectQuery(safeChainSQL)
		if fail {
			q.WillReturnError(errDown)
			return
		}
		q.WillReturnRows(chainRows(AncestorRow{UID: "wl-uid-1"}))
	}
	commit := func(mock sqlmock.Sqlmock, fail bool) {
		if fail {
			mock.ExpectCommit().WillReturnError(errDown)
			return
		}
		mock.ExpectCommit()
	}
	steps := []struct {
		name string
		run  step
		want string
	}{
		{"begin", begin, "connection reset"},
		{"find the workload by name", byName, "find workload train-abc"},
		{"upsert the workload", exec(upsertSafeWorkloadSQL), "upsert workload wl-uid-1"},
		{"read its parents", chain, "read the parents of workload wl-uid-1"},
		{"upsert the owner", exec(upsertOwnerSQL), "upsert owner PyTorchJob train-abc"},
		{"upsert the instance", exec(upsertInstanceSQL), "upsert instance pod-1"},
		{"link the instance", exec(upsertReferencesSQL), "link instance pod-1"},
		{"commit", commit, "connection reset"},
	}
	for failAt, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			store, mock := mockStore(t)
			pod := safePod()
			delete(pod.Labels, WorkloadUIDLabel)
			d := Derive(pod, pytorchChain(), tGPU, now)
			for i := 0; i <= failAt; i++ {
				steps[i].run(mock, i == failAt)
			}
			// A failed begin has no transaction, and a failed commit has ended it, so neither rolls back.
			if failAt > 0 && failAt < len(steps)-1 {
				mock.ExpectRollback()
			}
			_, err := store.Write(context.Background(), &d)
			if err == nil || !strings.Contains(err.Error(), s.want) {
				t.Fatalf("error %v, want one mentioning %q", err, s.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A parent row that does not scan, and a row error, fail the read of the chain.
func TestReadChainFailsOnABadRow(t *testing.T) {
	for name, rows := range map[string]*sqlmock.Rows{
		"a NULL uid":  sqlmock.NewRows([]string{"uid", "name", "namespace", "user_name", "kind"}).AddRow(nil, "a", "b", "c", "d"),
		"a row error": chainRows(AncestorRow{UID: "wl-uid-1"}).RowError(0, errDown),
	} {
		t.Run(name, func(t *testing.T) {
			store, mock := mockStore(t)
			d := Derive(safePod(), pytorchChain(), tGPU, now)
			mock.ExpectBegin()
			mock.ExpectExec(upsertSafeWorkloadSQL).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(safeChainSQL).WillReturnRows(rows)
			mock.ExpectRollback()
			if _, err := store.Write(context.Background(), &d); err == nil || !strings.Contains(err.Error(), "read the parents") {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestCloseMissingReportsTheFailure(t *testing.T) {
	store, mock := mockStore(t)
	mock.ExpectExec(closeMissingSQL).WillReturnError(errDown)
	if n, err := store.CloseMissing(context.Background(), []string{"pod-1"}); err == nil || n != 0 {
		t.Fatalf("closed %d, %v", n, err)
	}
}

func TestNullInt32(t *testing.T) {
	if v := nullInt32(nil); v.Valid {
		t.Errorf("nil = %+v", v)
	}
	code := int32(137)
	if v := nullInt32(&code); !v.Valid || v.Int32 != 137 {
		t.Errorf("137 = %+v", v)
	}
}

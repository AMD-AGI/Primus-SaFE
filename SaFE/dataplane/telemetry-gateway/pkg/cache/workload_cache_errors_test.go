/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// refreshQueries are the queries refresh sends, in order.
var refreshQueries = []string{
	"kubernetes instances", "ancestor references", "slurm tasks", "device bindings", "containers", "GPU indexes",
}

func mockCache(t *testing.T) (*WorkloadCache, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewWorkloadCache(db, time.Hour), mock
}

func emptyRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"x"}) }

// keptSources marks the sources so a test can tell they were left alone.
func keptSources(c *WorkloadCache) {
	c.src.dbPods = map[string]podEntry{"kept": {}}
	c.src.slurm.jobMap = map[string]*WorkloadInfo{"kept": {}}
}

func sourcesKept(c *WorkloadCache) bool {
	c.srcMu.Lock()
	defer c.srcMu.Unlock()
	return c.src.dbPods["kept"].info == nil && len(c.src.dbPods) == 1 && c.src.slurm.jobMap["kept"] != nil
}

// Whichever query of a refresh fails, every source stays as it was.
func TestRefreshKeepsEverySourceWhenAnyQueryFails(t *testing.T) {
	for failing, what := range refreshQueries {
		t.Run(what, func(t *testing.T) {
			c, mock := mockCache(t)
			keptSources(c)
			for i := 0; i < failing; i++ {
				mock.ExpectQuery(".").WillReturnRows(emptyRows())
			}
			mock.ExpectQuery(".").WillReturnError(errors.New("database down"))
			c.refresh(context.Background())
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if !sourcesKept(c) {
				t.Error("a failed refresh replaced the sources")
			}
		})
	}
}

// With bindings enabled a refresh reads the workloads they name, and keeps every source when that read fails.
func TestRefreshReadsTheBoundWorkloads(t *testing.T) {
	srv := bindingServer(t, nil)
	for _, fail := range []bool{true, false} {
		c, mock := mockCache(t)
		c.EnableBindings(BindingConfig{QueryURL: srv.URL})
		keptSources(c)
		for range refreshQueries {
			mock.ExpectQuery(".").WillReturnRows(emptyRows())
		}
		bound := mock.ExpectQuery("FROM workload w").WithArgs(sqlmock.AnyArg())
		if fail {
			bound.WillReturnError(errors.New("database down"))
		} else {
			bound.WillReturnRows(sqlmock.NewRows([]string{"uid", "root", "parent", "name", "namespace", "user", "infra", "kind", "id", "ws"}).
				AddRow("w1", "w1", "", "train", "ws1", "alice", "kubernetes", "PyTorchJob", "train", "ws1"))
		}
		c.refresh(context.Background())
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		if fail != sourcesKept(c) {
			t.Errorf("binding read failing %v: sources kept %v", fail, sourcesKept(c))
		}
		if !fail && c.src.bindingWorkloads["w1"] == nil {
			t.Errorf("bound workloads = %v", c.src.bindingWorkloads)
		}
	}
}

// A binding metric without a usable sample reads no workloads.
func TestRefreshWithoutUsableBindingsReadsNoWorkloads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	c, mock := mockCache(t)
	c.EnableBindings(BindingConfig{QueryURL: srv.URL})
	for range refreshQueries {
		mock.ExpectQuery(".").WillReturnRows(emptyRows())
	}
	c.refresh(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if c.src.bindings != nil || c.src.bindingWorkloads != nil {
		t.Errorf("bindings %v workloads %v", c.src.bindings, c.src.bindingWorkloads)
	}
}

// A poll rereads the Slurm/Spur jobs and the bindings, and keeps both when either read fails.
func TestPollKeepsTheSourcesWhenAReadFails(t *testing.T) {
	srv := bindingServer(t, nil)
	for _, failing := range []string{"slurm tasks", "bound workloads"} {
		c, mock := mockCache(t)
		c.EnableBindings(BindingConfig{QueryURL: srv.URL})
		keptSources(c)
		if failing == "slurm tasks" {
			mock.ExpectQuery(".").WillReturnError(errors.New("database down"))
		} else {
			mock.ExpectQuery(".").WillReturnRows(emptyRows())
			mock.ExpectQuery(".").WillReturnError(errors.New("database down"))
		}
		c.poll(context.Background())
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		if !sourcesKept(c) {
			t.Errorf("a failed read of the %s replaced the sources", failing)
		}
	}

	c, mock := mockCache(t)
	keptSources(c)
	mock.ExpectQuery(".").WillReturnRows(emptyRows())
	c.poll(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if c.src.slurm.jobMap["kept"] != nil {
		t.Error("a poll kept the previous Slurm/Spur jobs")
	}
}

// Rows that cannot be read, and device bindings without a node or address, are skipped.
func TestRefreshSkipsUnreadableRows(t *testing.T) {
	srv := bindingServer(t, nil)
	c, mock := mockCache(t)
	c.EnableBindings(BindingConfig{QueryURL: srv.URL})
	bad := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"x"}).AddRow("x") }
	mock.ExpectQuery(".").WillReturnRows(bad())
	mock.ExpectQuery(".").WillReturnRows(bad())
	mock.ExpectQuery(".").WillReturnRows(bad())
	mock.ExpectQuery(".").WillReturnRows(sqlmock.NewRows([]string{"pod", "node", "address"}).
		AddRow("pod-1", "", "gpu-0").AddRow("pod-1", "node-a", "").AddRow("x", "y", nil))
	mock.ExpectQuery(".").WillReturnRows(bad())
	mock.ExpectQuery(".").WillReturnRows(bad())
	mock.ExpectQuery(".").WithArgs(sqlmock.AnyArg()).WillReturnRows(bad())
	c.refresh(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(c.src.dbPods) != 0 || len(c.src.devices) != 0 || len(c.src.containers) != 0 || len(c.src.bindingWorkloads) != 0 {
		t.Errorf("unreadable rows were indexed: pods %v devices %v containers %v bound %v",
			c.src.dbPods, c.src.devices, c.src.containers, c.src.bindingWorkloads)
	}
}

func TestWorkloadCacheSettings(t *testing.T) {
	c := NewWorkloadCache(nil, 0)
	if c.reconcileInterval != DefaultReconcileInterval {
		t.Errorf("reconcile interval = %v", c.reconcileInterval)
	}
	c.SetPollInterval(time.Second)
	if c.pollInterval != time.Second {
		t.Errorf("poll interval = %v", c.pollInterval)
	}
	c.EnableBindings(BindingConfig{QueryURL: "http://vmselect/api/v1/query"})
	if len(c.bindings) != 1 || c.bindings[0].cfg.Metric != DefaultBindingMetric {
		t.Errorf("bindings = %+v", c.bindings)
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// Data classes of GET /retention.
const (
	ClassMetrics         = "metrics"
	ClassContainerLogs   = "container_logs"
	ClassKernelLogs      = "kernel_logs"
	ClassServiceLogs     = "service_logs"
	ClassProcessLogs     = "process_logs"
	ClassK8sEvents       = "k8s_events"
	ClassWorkloadRecords = "workload_records"
)

// Status of a retention entry.
const (
	RetentionOK          = "ok"
	RetentionUnavailable = "unavailable"
	// RetentionNotChecked is a class whose earliest data is not looked up.
	RetentionNotChecked = "not_checked"
)

// RetentionItem is how long one data class is kept and the earliest data there is now. Retention
// is empty and RetentionSeconds 0 for data kept until it is deleted. Earliest is a day for the
// logs, which are found by their daily index; for k8s_events it is the oldest last_timestamp, the
// time the retention of container_event goes by.
type RetentionItem struct {
	Class            string  `json:"class"`
	Store            string  `json:"store"`
	Retention        string  `json:"retention"`
	RetentionSeconds int64   `json:"retention_seconds"`
	Earliest         *string `json:"earliest,omitempty"`
	Status           string  `json:"status"`
	Error            string  `json:"error,omitempty"`
}

// RetentionResponse is the body of GET /retention.
type RetentionResponse struct {
	Items []RetentionItem `json:"items"`
	Meta
}

type retentionClass struct {
	class string
	store string
	// kind is the log kind of a class kept in OpenSearch.
	kind     string
	earliest func(a *API, ctx context.Context) (*time.Time, error)
}

func logEarliest(kind string) func(a *API, ctx context.Context) (*time.Time, error) {
	return func(a *API, ctx context.Context) (*time.Time, error) {
		prefix := a.cfg.Logs.Kinds[kind].Prefix
		names, err := a.stores.OpenSearch.IndexNames(ctx, prefix+"*")
		if err != nil {
			return nil, err
		}
		day, ok := earliestIndexDay(names, prefix, a.dateFormat())
		if !ok {
			return nil, nil
		}
		return &day, nil
	}
}

func pgEarliest(query string) func(a *API, ctx context.Context) (*time.Time, error) {
	return func(a *API, ctx context.Context) (*time.Time, error) {
		var t sql.NullTime
		err := a.stores.Postgres.Do(ctx, func(ctx context.Context, db *sql.DB) error {
			return db.QueryRowContext(ctx, query).Scan(&t)
		})
		if err != nil || !t.Valid {
			return nil, err
		}
		return &t.Time, nil
	}
}

var retentionClasses = []retentionClass{
	{class: ClassMetrics, store: store.VictoriaMetrics},
	{class: ClassContainerLogs, store: store.OpenSearch, kind: LogKindContainer, earliest: logEarliest(LogKindContainer)},
	{class: ClassKernelLogs, store: store.OpenSearch, kind: LogKindKernel, earliest: logEarliest(LogKindKernel)},
	{class: ClassServiceLogs, store: store.OpenSearch, kind: LogKindService, earliest: logEarliest(LogKindService)},
	{class: ClassProcessLogs, store: store.OpenSearch, kind: LogKindProcess, earliest: logEarliest(LogKindProcess)},
	{class: ClassK8sEvents, store: store.Postgres, earliest: pgEarliest(`SELECT MIN(last_timestamp) FROM container_event`)},
	{class: ClassWorkloadRecords, store: store.Postgres, earliest: pgEarliest(`SELECT MIN(created_at) FROM workload`)},
}

// handleRetention never fails as a whole: a store that does not answer marks its classes
// unavailable.
func (a *API) handleRetention(w http.ResponseWriter, r *http.Request) {
	resp := &RetentionResponse{Items: make([]RetentionItem, len(retentionClasses))}
	var wg sync.WaitGroup
	for i, c := range retentionClasses {
		d := a.cfg.Retention[c.class]
		item := &resp.Items[i]
		*item = RetentionItem{Class: c.class, Store: c.store, Retention: FormatDuration(d),
			RetentionSeconds: int64(d / time.Second), Status: RetentionNotChecked}
		// A log kind with no index prefix configured would list every index.
		if c.earliest == nil || (c.kind != "" && a.cfg.Logs.Kinds[c.kind].Prefix == "") {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			t, err := c.earliest(a, r.Context())
			if err != nil {
				item.Status, item.Error = RetentionUnavailable, err.Error()
				return
			}
			item.Status, item.Earliest = RetentionOK, formatTimePtr(t)
		}()
	}
	wg.Wait()
	a.writeJSON(w, http.StatusOK, resp)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"k8s.io/klog/v2"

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
	// Nodes is, for process_logs, the nodes that wrote process records; absent when they could not be read, or
	// were read in part.
	Nodes *ProcessNodes `json:"nodes,omitempty"`
}

// ProcessNodes are the nodes that wrote process records within the retention: when each last did, and how many
// records it dropped at the export's per-minute cap over the last Window. A node missing from Items wrote nothing in
// the retention; one with an old LastRecordAt has written nothing since, so an empty search for a later window says
// nothing about it.
type ProcessNodes struct {
	Window string            `json:"window"`
	Items  []ProcessNodeItem `json:"items"`
}

// ProcessNodeItem is one node of ProcessNodes.
type ProcessNodeItem struct {
	Node          string  `json:"node"`
	LastRecordAt  string  `json:"last_record_at"`
	Dropped       int64   `json:"dropped"`
	LastDroppedAt *string `json:"last_dropped_at,omitempty"`
}

// processNodesWindow is how far back the drops are added up.
const processNodesWindow = 24 * time.Hour

// maxProcessNodes bounds the nodes listed.
const maxProcessNodes = 2000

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
			if c.class == ClassProcessLogs {
				nodes, err := a.processNodes(r.Context())
				if err != nil {
					klog.Warningf("[retention] the nodes of the process records: %v", err)
					return
				}
				item.Nodes = nodes
			}
		}()
	}
	wg.Wait()
	a.writeJSON(w, http.StatusOK, resp)
}

// processNodes reads, per node, its newest process record and the records Tetragon reported dropping at its export
// rate limit (rate_limit_info, one a minute while it drops) over the last processNodesWindow. A partial answer, one
// that timed out or lacks a shard, is an error: the nodes of the shards missing would be missing from it.
func (a *API) processNodes(ctx context.Context) (*ProcessNodes, error) {
	since := formatTime(a.now().Add(-processNodesWindow))
	timeout := ""
	if t := a.cfg.Logs.SearchTimeout; t > 0 {
		timeout = fmt.Sprintf(`"timeout":"%dms",`, t.Milliseconds())
	}
	body := fmt.Sprintf(`{"size":0,%s"aggs":{"nodes":{"terms":{"field":"node_name.keyword","size":%d},"aggs":{`+
		`"last":{"max":{"field":"@timestamp"}},`+
		`"recent":{"filter":{"range":{"@timestamp":{"gte":%q}}},"aggs":{"drops":{"filter":{"exists":{"field":%q}},`+
		`"aggs":{"dropped":{"sum":{"field":%q}},"last":{"max":{"field":"@timestamp"}}}}}}}}}}`,
		timeout, maxProcessNodes, since, droppedField, droppedField)
	raw, err := a.stores.OpenSearch.Search(ctx, []string{a.cfg.Logs.Kinds[LogKindProcess].Prefix + "*"}, []byte(body))
	if err != nil {
		return nil, err
	}
	type maxValue struct {
		Value *float64 `json:"value"`
	}
	var out struct {
		TimedOut bool `json:"timed_out"`
		Shards   struct {
			Total  int `json:"total"`
			Failed int `json:"failed"`
		} `json:"_shards"`
		Aggregations struct {
			Nodes struct {
				Buckets []struct {
					Key    string   `json:"key"`
					Last   maxValue `json:"last"`
					Recent struct {
						Drops struct {
							Dropped maxValue `json:"dropped"`
							Last    maxValue `json:"last"`
						} `json:"drops"`
					} `json:"recent"`
				} `json:"buckets"`
			} `json:"nodes"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode the nodes of the process records: %w", err)
	}
	if out.TimedOut || out.Shards.Failed > 0 {
		return nil, fmt.Errorf("a partial answer: timed out %t, %d of %d shards failed", out.TimedOut,
			out.Shards.Failed, out.Shards.Total)
	}
	nodes := &ProcessNodes{Window: fmt.Sprintf("%dh", int(processNodesWindow.Hours())), Items: []ProcessNodeItem{}}
	millis := func(v maxValue) *string {
		if v.Value == nil {
			return nil
		}
		return formatTimePtr(ptrTo(time.UnixMilli(int64(*v.Value))))
	}
	for _, b := range out.Aggregations.Nodes.Buckets {
		last := millis(b.Last)
		if last == nil {
			continue
		}
		item := ProcessNodeItem{Node: b.Key, LastRecordAt: *last}
		if d := b.Recent.Drops.Dropped.Value; d != nil && *d > 0 {
			item.Dropped, item.LastDroppedAt = int64(*d), millis(b.Recent.Drops.Last)
		}
		nodes.Items = append(nodes.Items, item)
	}
	sort.Slice(nodes.Items, func(i, j int) bool { return nodes.Items[i].Node < nodes.Items[j].Node })
	return nodes, nil
}

// droppedField is the count of a rate_limit_info record, which process-enricher writes as a number.
const droppedField = "rate_limit_info.number_of_dropped_process_events"

// ptrTo is a pointer to a copy of v.
func ptrTo[T any](v T) *T { return &v }

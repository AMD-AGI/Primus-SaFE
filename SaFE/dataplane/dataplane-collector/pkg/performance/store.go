/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package performance provides the unified training_performance write and query layer.
// The log and W&B ingest and the inference scraper write through this package.
package performance

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"k8s.io/klog/v2"
)

const (
	DataSourceLog   = "log"
	DataSourceWandB = "wandb"
)

// callTimeout bounds each statement, so a connection that stops answering fails the call instead of
// holding the request, the scrape or the reload that made it.
const callTimeout = 10 * time.Second

// Record is a unified training performance data point.
type Record struct {
	WorkloadID  string
	NodeName    string
	DataSource  string
	Iteration   int
	Serial      int
	Performance map[string]any
	CreatedAt   time.Time
}

// DB wraps the PostgreSQL connection for training_performance operations.
type DB struct {
	db *sql.DB
}

// NewDB creates a new performance DB wrapper.
func NewDB(sqlDB *sql.DB) *DB {
	return &DB{db: sqlDB}
}

// Upsert inserts or merges a training performance record.
// On conflict (workload_id, data_source, serial, iteration), merges the performance JSON.
func (d *DB) Upsert(ctx context.Context, r *Record) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	perfJSON, err := json.Marshal(r.Performance)
	if err != nil {
		return fmt.Errorf("marshal performance: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err = d.db.ExecContext(ctx, `
		INSERT INTO training_performance (workload_id, node_name, data_source, iteration, serial, performance, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (workload_id, data_source, serial, iteration) DO UPDATE SET
			performance = training_performance.performance || EXCLUDED.performance,
			created_at = LEAST(training_performance.created_at, EXCLUDED.created_at)`,
		r.WorkloadID, r.NodeName, r.DataSource, r.Iteration, r.Serial, perfJSON, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("upsert training_performance: %w", err)
	}
	klog.V(2).Infof("Upserted training_performance: workload=%s source=%s iter=%d",
		r.WorkloadID, r.DataSource, r.Iteration)
	return nil
}

// Canonical training_events.event_type values, produced by the built-in
// patterns seeded in migration 052. An operator who adds a pattern with a new
// subtype gets that subtype recorded verbatim rather than dropped.
const (
	EventTypeStartTrain     = "StartTrain"
	EventTypeEndTrain       = "EndTrain"
	EventTypeCheckpointSave = "CheckpointSave"
	EventTypeCheckpointLoad = "CheckpointLoad"
)

// Event is a training lifecycle event extracted from a log line.
type Event struct {
	WorkloadID string
	NodeName   string
	EventType  string
	Details    map[string]string
	// Fingerprint identifies the event occurrence. Deliveries of the same log
	// line share one; distinct events differ, because the time of the line or
	// the iteration or path it reports is part of what it is taken over.
	Fingerprint string
	CreatedAt   time.Time
}

// EventFingerprint derives an event's identity from what produced it: the line
// and, when known, the second it was written, its own timestamp or the one
// telemetry-gateway sends with it. A redelivery of the line carries both
// unchanged; the same text again later (a second "Starting training" after a
// restart) is another event.
func EventFingerprint(workloadID, nodeName, eventType, message string, at time.Time) string {
	parts := []string{workloadID, nodeName, eventType, message}
	if !at.IsZero() {
		parts = append(parts, strconv.FormatInt(at.Unix(), 10))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// InsertEvent records a training event, ignoring a redelivery of one already
// stored; it tells whether the event was new.
func (d *DB) InsertEvent(ctx context.Context, e *Event) (bool, error) {
	if e.WorkloadID == "" || e.EventType == "" {
		return false, fmt.Errorf("event needs a workload and a type")
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	detailsJSON, err := json.Marshal(e.Details)
	if err != nil {
		return false, fmt.Errorf("marshal details: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO training_events (workload_id, node_name, event_type, details, fingerprint, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (fingerprint) DO NOTHING`,
		e.WorkloadID, e.NodeName, e.EventType, detailsJSON, e.Fingerprint, e.CreatedAt)
	if err != nil {
		return false, fmt.Errorf("insert training_events: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListEnabledPatterns returns all enabled log patterns by priority (lowest number = highest priority)
// and then by id, so patterns of one priority keep their order from one load to the next.
func (d *DB) ListEnabledPatterns(ctx context.Context) ([]PatternRow, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, name, pattern, pattern_type, event_subtype, framework, priority, confidence, updated_at
		FROM training_log_pattern
		WHERE enabled = TRUE
		ORDER BY priority ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []PatternRow
	for rows.Next() {
		var r PatternRow
		if err := rows.Scan(&r.ID, &r.Name, &r.Pattern, &r.PatternType, &r.EventSubtype,
			&r.Framework, &r.Priority, &r.Confidence, &r.UpdatedAt); err != nil {
			return nil, err
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// AddPatternHits adds n to the hit counter of a pattern.
func (d *DB) AddPatternHits(ctx context.Context, patternID, n int64) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := d.db.ExecContext(ctx, `
		UPDATE training_log_pattern SET hit_count = hit_count + $2 WHERE id = $1`, patternID, n)
	return err
}

// ErrUnknownPod is WorkloadOfPod's answer for a pod no workload instance is recorded for, or more than one
// workload's.
var ErrUnknownPod = errors.New("the pod is not a known workload instance")

// WorkloadOfPod returns the root workload of a pod, by its uid or, without one, by its name, as the
// scraper's target queries join the pod to its workload.
func (d *DB) WorkloadOfPod(ctx context.Context, podUID, podName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	rows, err := d.db.QueryContext(ctx, `
		SELECT DISTINCT COALESCE(NULLIF(w.root_uid, ''), w.uid)
		FROM workload_instances wi
		JOIN workload_instance_reference ref
		  ON ref.infra_type = wi.infra_type AND ref.instance_id = wi.instance_id
		JOIN workload w ON w.uid = ref.workload_uid
		WHERE w.deleted_at IS NULL
		  AND CASE WHEN $1 <> '' THEN wi.instance_id = $1 ELSE wi.name = $2 END
		LIMIT 2`, podUID, podName)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var roots []string
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return "", err
		}
		roots = append(roots, root)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(roots) != 1 {
		return "", ErrUnknownPod
	}
	return roots[0], nil
}

// RunSerial returns the serial of a W&B run of a workload: the one its earlier points carry (stored
// true), or else the next after the workload's largest. The caller keeps what it assigns, since two new
// runs read the same largest until one has written.
func (d *DB) RunSerial(ctx context.Context, workloadID, runID string) (serial int, stored bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err = d.db.QueryRowContext(ctx, `
		SELECT COALESCE(s.serial, n.next), s.serial IS NOT NULL
		FROM (SELECT COALESCE(MAX(serial), 0) + 1 AS next FROM training_performance
		      WHERE workload_id = $1 AND data_source = $2) n
		LEFT JOIN LATERAL (SELECT serial FROM training_performance
		      WHERE workload_id = $1 AND data_source = $2 AND performance->>'run_id' = $3 LIMIT 1) s ON TRUE`,
		workloadID, DataSourceWandB, runID).Scan(&serial, &stored)
	return serial, stored, err
}

// PatternRow is a row from training_log_pattern.
type PatternRow struct {
	ID           int64
	Name         *string
	Pattern      string
	PatternType  string
	EventSubtype *string
	Framework    *string
	Priority     int
	Confidence   float64
	UpdatedAt    time.Time
}

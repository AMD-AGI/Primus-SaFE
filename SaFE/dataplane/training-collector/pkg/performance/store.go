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
	"fmt"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"k8s.io/klog/v2"
)

const (
	DataSourceLog         = "log"
	DataSourceWandB       = "wandb"
	DataSourceTensorBoard = "tensorflow"
)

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
	// line share one; distinct events differ, because the iteration or path
	// they report is part of the line the fingerprint is taken over.
	Fingerprint string
	CreatedAt   time.Time
}

// EventFingerprint derives an event's identity from what produced it.
//
// Ingest timestamps cannot be used: neither the NFS watcher nor the HTTP path
// carries the log line's own time, so a replay after an analyzer restart looks
// like a new occurrence. The line text can, since an event that repeats for a
// real reason reports a different iteration, step or path.
func EventFingerprint(workloadID, nodeName, eventType, message string) string {
	sum := sha256.Sum256([]byte(strings.Join(
		[]string{workloadID, nodeName, eventType, message}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// InsertEvent records a training event, ignoring a redelivery of one already
// stored.
func (d *DB) InsertEvent(ctx context.Context, e *Event) error {
	if e.WorkloadID == "" || e.EventType == "" {
		return fmt.Errorf("event needs a workload and a type")
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	detailsJSON, err := json.Marshal(e.Details)
	if err != nil {
		return fmt.Errorf("marshal details: %w", err)
	}

	_, err = d.db.ExecContext(ctx, `
		INSERT INTO training_events (workload_id, node_name, event_type, details, fingerprint, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (fingerprint) DO NOTHING`,
		e.WorkloadID, e.NodeName, e.EventType, detailsJSON, e.Fingerprint, e.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert training_events: %w", err)
	}
	return nil
}

// ListEnabledPatterns returns all enabled log patterns ordered by priority (lowest number = highest priority).
func (d *DB) ListEnabledPatterns(ctx context.Context) ([]PatternRow, error) {
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, name, pattern, pattern_type, event_subtype, framework, priority, confidence, updated_at
		FROM training_log_pattern
		WHERE enabled = TRUE
		ORDER BY priority ASC`)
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

// HasPatternChanges returns true if any patterns changed after `since`.
func (d *DB) HasPatternChanges(ctx context.Context, since time.Time) (bool, error) {
	var count int
	err := d.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM training_log_pattern WHERE updated_at > $1`, since).Scan(&count)
	return count > 0, err
}

// IncrementPatternHit increments the hit counter for a pattern.
func (d *DB) IncrementPatternHit(ctx context.Context, patternID int64) {
	_, _ = d.db.ExecContext(ctx, `
		UPDATE training_log_pattern SET hit_count = hit_count + 1 WHERE id = $1`, patternID)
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

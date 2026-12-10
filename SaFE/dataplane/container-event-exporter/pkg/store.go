/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"k8s.io/klog/v2"
)

type ContainerEvent struct {
	EventUID        string
	Namespace       string
	PodName         string
	PodUID          string
	ContainerName   string
	EventType       string
	Reason          string
	Message         string
	FirstTimestamp  time.Time
	LastTimestamp   time.Time
	Count           int32
	SourceHost      string
	SourceComponent string
	InvolvedUID     string
	InvolvedKind    string
	InvolvedName    string
	// podLookup is how the pod uid of an event on a controller is still to be found; not a column.
	podLookup podAction
}

type Store struct {
	db *sql.DB
}

func NewStore(cfg DatabaseConfig) (*Store, error) {
	db, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) EnsureSchema(ctx context.Context) error {
	ddl := `
CREATE TABLE IF NOT EXISTS container_event (
    id              BIGSERIAL PRIMARY KEY,
    namespace       VARCHAR(256) NOT NULL,
    pod_name        VARCHAR(256) NOT NULL,
    pod_uid         VARCHAR(128),
    container_name  VARCHAR(256),
    event_type      VARCHAR(32) NOT NULL,
    reason          VARCHAR(128),
    message         TEXT,
    first_timestamp TIMESTAMPTZ NOT NULL,
    last_timestamp  TIMESTAMPTZ NOT NULL,
    count           INT DEFAULT 1,
    source_host     VARCHAR(256),
    source_component VARCHAR(128),
    involved_uid    VARCHAR(128),
    involved_kind   VARCHAR(64),
    involved_name   VARCHAR(256),
    created_at      TIMESTAMPTZ DEFAULT NOW()
);

ALTER TABLE container_event ADD COLUMN IF NOT EXISTS event_uid VARCHAR(128);

CREATE INDEX IF NOT EXISTS idx_container_event_ns
    ON container_event (namespace, last_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_container_event_pod_uid
    ON container_event (pod_uid, last_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_container_event_reason
    ON container_event (reason, last_timestamp DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_container_event_event_uid
    ON container_event (event_uid);
CREATE INDEX IF NOT EXISTS idx_container_event_last_ts
    ON container_event (last_timestamp);
`
	_, err := s.db.ExecContext(ctx, ddl)
	return err
}

var eventColumns = []string{
	"event_uid", "namespace", "pod_name", "pod_uid", "container_name",
	"event_type", "reason", "message", "first_timestamp", "last_timestamp",
	"count", "source_host", "source_component", "involved_uid", "involved_kind", "involved_name",
}

// upsertSuffix keeps one row per event: a later state of the event moves
// its last timestamp and count forward, and an older replay of it, as an
// informer relist or a concurrent flush delivers, changes nothing it has
// already seen. The pod columns are filled when empty and never replaced.
const upsertSuffix = ` ON CONFLICT (event_uid) DO UPDATE SET
    first_timestamp = LEAST(container_event.first_timestamp, EXCLUDED.first_timestamp),
    last_timestamp  = GREATEST(container_event.last_timestamp, EXCLUDED.last_timestamp),
    count           = GREATEST(container_event.count, EXCLUDED.count),
    message         = CASE WHEN EXCLUDED.last_timestamp >= container_event.last_timestamp
                           THEN EXCLUDED.message ELSE container_event.message END,
    event_type      = CASE WHEN EXCLUDED.last_timestamp >= container_event.last_timestamp
                           THEN EXCLUDED.event_type ELSE container_event.event_type END,
    reason          = CASE WHEN EXCLUDED.last_timestamp >= container_event.last_timestamp
                           THEN EXCLUDED.reason ELSE container_event.reason END,
    container_name  = COALESCE(NULLIF(EXCLUDED.container_name, ''), container_event.container_name),
    pod_name        = COALESCE(NULLIF(container_event.pod_name, ''), EXCLUDED.pod_name),
    pod_uid         = COALESCE(NULLIF(container_event.pod_uid, ''), EXCLUDED.pod_uid),
    source_host     = COALESCE(NULLIF(EXCLUDED.source_host, ''), container_event.source_host)`

// rowsPerStatement keeps one INSERT under Postgres's limit of 65535 bind parameters.
var rowsPerStatement = 65535 / len(eventColumns)

// BatchInsert writes events, one row per event uid.
func (s *Store) BatchInsert(ctx context.Context, events []ContainerEvent) error {
	events = latestPerEvent(events)
	for start := 0; start < len(events); start += rowsPerStatement {
		if err := s.insert(ctx, events[start:min(start+rowsPerStatement, len(events))]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) insert(ctx context.Context, events []ContainerEvent) error {
	var (
		valueStrings []string
		args         []interface{}
	)
	for i, e := range events {
		base := i * len(eventColumns)
		placeholders := make([]string, len(eventColumns))
		for j := range eventColumns {
			placeholders[j] = fmt.Sprintf("$%d", base+j+1)
		}
		valueStrings = append(valueStrings, "("+strings.Join(placeholders, ",")+")")
		var uid interface{}
		if e.EventUID != "" {
			uid = e.EventUID
		}
		args = append(args,
			uid, e.Namespace, e.PodName, e.PodUID, e.ContainerName,
			e.EventType, e.Reason, e.Message, e.FirstTimestamp, e.LastTimestamp,
			e.Count, e.SourceHost, e.SourceComponent, e.InvolvedUID, e.InvolvedKind, e.InvolvedName,
		)
	}

	query := fmt.Sprintf("INSERT INTO container_event (%s) VALUES %s",
		strings.Join(eventColumns, ","), strings.Join(valueStrings, ",")) + upsertSuffix
	_, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		klog.Errorf("batch insert %d events failed: %v", len(events), err)
	}
	return err
}

// latestPerEvent keeps the last state of each event in the batch: one
// statement may not upsert the same row twice. Events without a uid are
// kept as they are.
func latestPerEvent(events []ContainerEvent) []ContainerEvent {
	at := make(map[string]int, len(events))
	out := make([]ContainerEvent, 0, len(events))
	for _, e := range events {
		if e.EventUID == "" {
			out = append(out, e)
			continue
		}
		if i, ok := at[e.EventUID]; ok {
			out[i] = e
			continue
		}
		at[e.EventUID] = len(out)
		out = append(out, e)
	}
	return out
}

// retentionBatch bounds one delete, so pruning a large backlog does not
// hold a long lock on the table.
const retentionBatch = 5000

// DeleteOlderThan removes events last seen before cutoff and returns how
// many it removed.
func (s *Store) DeleteOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, `DELETE FROM container_event WHERE id IN (
    SELECT id FROM container_event WHERE last_timestamp < $1 LIMIT $2)`, cutoff, retentionBatch)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < retentionBatch {
			return total, nil
		}
	}
}

func (s *Store) Close() error {
	return s.db.Close()
}

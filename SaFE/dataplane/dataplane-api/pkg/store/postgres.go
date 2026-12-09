/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "github.com/lib/pq"
)

// PostgresDB is the robust database. A nil *PostgresDB is a store that is not configured.
type PostgresDB struct {
	db      *sql.DB
	timeout time.Duration
}

// OpenPostgres opens a pool without connecting: dataplane-api starts and serves the other stores
// while Postgres is down, and answers 503 for what needs it.
func OpenPostgres(dsn string, maxOpen, maxIdle int, timeout time.Duration) (*PostgresDB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	return NewPostgres(db, timeout), nil
}

// NewPostgres wraps an open pool.
func NewPostgres(db *sql.DB, timeout time.Duration) *PostgresDB {
	return &PostgresDB{db: db, timeout: timeout}
}

// Do runs fn under the store timeout and reports its failure as the store's. A query cut by the
// timeout fails with the driver's cancellation error, so the timeout is read off the context.
func (p *PostgresDB) Do(ctx context.Context, fn func(ctx context.Context, db *sql.DB) error) error {
	if p == nil {
		return &Error{Store: Postgres, Err: ErrNotConfigured}
	}
	ctx, cancel := withTimeout(ctx, p.timeout)
	defer cancel()
	err := fn(ctx, p.db)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{Store: Postgres, Timeout: true, Err: err}
	}
	return wrap(Postgres, err)
}

// Ping checks that the database answers.
func (p *PostgresDB) Ping(ctx context.Context) error {
	return p.Do(ctx, func(ctx context.Context, db *sql.DB) error { return db.PingContext(ctx) })
}

// Close closes the pool.
func (p *PostgresDB) Close() error {
	if p == nil {
		return nil
	}
	return p.db.Close()
}

func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

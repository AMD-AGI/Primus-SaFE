/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package db provides the PostgreSQL connection pool telemetry-gateway opens.
package db

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/lib/pq"
	"k8s.io/klog/v2"
)

const defaultConnMaxLifetime = 30 * time.Minute

// Config controls pool sizing for a combined deployment.
type Config struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

func (c Config) withDefaults() Config {
	if c.MaxOpenConns <= 0 {
		c.MaxOpenConns = 10
	}
	if c.MaxIdleConns <= 0 {
		c.MaxIdleConns = 3
	}
	if c.ConnMaxLifetime <= 0 {
		c.ConnMaxLifetime = defaultConnMaxLifetime
	}
	return c
}

// Pool wraps a single database/sql connection pool.
type Pool struct {
	sql   *sql.DB
	owned bool
}

// Open creates and owns a new PostgreSQL pool.
func Open(cfg Config) (*Pool, error) {
	cfg = cfg.withDefaults()
	sqlDB, err := sql.Open("postgres", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	applySettings(sqlDB, cfg)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	klog.Infof("PostgreSQL pool opened (max_open=%d max_idle=%d)", cfg.MaxOpenConns, cfg.MaxIdleConns)
	return &Pool{sql: sqlDB, owned: true}, nil
}

// Attach wraps an existing *sql.DB without taking ownership. Prefer Open in
// combined deployments so pool sizing stays in one place.
func Attach(sqlDB *sql.DB) *Pool {
	return &Pool{sql: sqlDB, owned: false}
}

func applySettings(db *sql.DB, cfg Config) {
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
}

// DB returns the underlying connection pool for query execution.
func (p *Pool) DB() *sql.DB {
	return p.sql
}

// Ping checks database connectivity.
func (p *Pool) Ping() error {
	return p.sql.Ping()
}

// Stats returns pool statistics from database/sql.
func (p *Pool) Stats() sql.DBStats {
	return p.sql.Stats()
}

// Owned reports whether this wrapper should close the pool on shutdown.
func (p *Pool) Owned() bool {
	return p.owned
}

// Close shuts down the pool when this wrapper owns it.
func (p *Pool) Close() {
	if p.sql != nil && p.owned {
		p.sql.Close()
		klog.Info("PostgreSQL pool closed")
	}
}

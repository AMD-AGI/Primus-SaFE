/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package migrations keeps the schema of the robust database. telemetry-gateway applies it at start,
// before it serves: the migrations ship in its image, run forward by version under an advisory lock, each
// in one transaction with the row that records it, and the Grafana read grants are renewed every time.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"

	"k8s.io/klog/v2"
)

//go:embed sql/*.sql
var files embed.FS

//go:embed grafana_grants.sql
var grafanaGrants string

// lockKey serialises replicas that start together; any other holder of this key would block them.
const lockKey int64 = 0x5afeda7a0001

const versionTable = `CREATE TABLE IF NOT EXISTS dataplane_schema_migrations (
    version    INT PRIMARY KEY,
    name       TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`

// Migration is one embedded file sql/<version>_<name>.sql.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// Load returns the embedded migrations in version order.
func Load() ([]Migration, error) {
	return load(files, "sql")
}

func load(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []Migration
	seen := map[int]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		base := strings.TrimSuffix(e.Name(), ".sql")
		num, name, ok := strings.Cut(base, "_")
		version, err := strconv.Atoi(num)
		if !ok || err != nil || version <= 0 || name == "" {
			return nil, fmt.Errorf("migration %s: want <version>_<name>.sql", e.Name())
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("migrations %s and %s share version %d", prev, e.Name(), version)
		}
		seen[version] = e.Name()
		body, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: version, Name: name, SQL: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Apply brings db forward to the newest embedded migration and renews the Grafana grants. A database
// already past this image's migrations is left alone, so an older image can still start against it.
func Apply(ctx context.Context, db *sql.DB) error {
	ms, err := Load()
	if err != nil {
		return err
	}
	return apply(ctx, db, ms)
}

func apply(ctx context.Context, db *sql.DB, ms []Migration) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("take the migration lock: %w", err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, lockKey); err != nil {
			klog.Warningf("Releasing the migration lock: %v", err)
		}
	}()

	if _, err := conn.ExecContext(ctx, versionTable); err != nil {
		return fmt.Errorf("create dataplane_schema_migrations: %w", err)
	}
	var current int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM dataplane_schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}

	latest := current
	for _, m := range ms {
		if m.Version <= current {
			continue
		}
		if err := applyOne(ctx, conn, m); err != nil {
			return err
		}
		klog.Infof("Applied schema migration %d_%s", m.Version, m.Name)
		latest = m.Version
	}
	if n := len(ms); n > 0 && current > ms[n-1].Version {
		klog.Warningf("The database is at schema version %d, newer than this image's %d", current, ms[n-1].Version)
	} else {
		klog.Infof("Schema at version %d", latest)
	}

	// Grafana's read access is a convenience; the gateway serves without it.
	if _, err := conn.ExecContext(ctx, grafanaGrants); err != nil {
		klog.Warningf("Granting the Grafana role failed, continuing without it: %v", err)
	}
	return nil
}

func applyOne(ctx context.Context, conn *sql.Conn, m Migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("migration %d_%s: %w", m.Version, m.Name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO dataplane_schema_migrations (version, name) VALUES ($1, $2)`, m.Version, m.Name); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record migration %d_%s: %w", m.Version, m.Name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %d_%s: %w", m.Version, m.Name, err)
	}
	return nil
}

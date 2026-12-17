/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package dbtest gives a test a database with the robust schema in a schema of its own, dropped
// afterwards. The schema is built from telemetry-gateway's migration files, read from the
// repository, as telemetry-gateway owns the migrations. Tests using it skip unless
// DATAPLANE_TEST_DSN names a Postgres whose user may create schemas.
package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// EnvVar names the Postgres the database-backed tests use.
const EnvVar = "DATAPLANE_TEST_DSN"

var seq atomic.Int64

// migrationLock is the advisory lock the migrations of a test schema run under: telemetry-gateway's,
// which pkg/api's database tests take too, so the packages of this module that migrate a schema
// at the same time wait for one another.
const migrationLock int64 = 0x5afeda7a0001

// MigrationsDir is telemetry-gateway's migration directory.
func MigrationsDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "telemetry-gateway", "pkg", "migrations", "sql")
}

// Open returns a database whose search path is a new schema holding the migrated robust schema.
func Open(t testing.TB) *sql.DB {
	t.Helper()
	dsn := os.Getenv(EnvVar)
	if dsn == "" {
		t.Skipf("%s not set; skipping database-backed test", EnvVar)
	}
	files, err := filepath.Glob(filepath.Join(MigrationsDir(), "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations in %s: %v", MigrationsDir(), err)
	}
	sort.Strings(files)

	schema := fmt.Sprintf("dpapi_test_%d_%d", time.Now().UnixNano(), seq.Add(1))
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open %s: %v", EnvVar, err)
	}
	ctx := context.Background()
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
			t.Logf("drop schema %s: %v", schema, err)
		}
		admin.Close()
	})
	scoped, err := withSearchPath(dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", scoped)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// Each package's tests run in a process of their own, all on one database; the migrations create
	// objects of the whole database, such as extensions, which concurrent migrations conflict on.
	lock, err := admin.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		t.Fatalf("lock the migrations: %v", err)
	}
	defer func() { _, _ = lock.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLock) }()
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("migration %s: %v", filepath.Base(f), err)
		}
	}
	return db
}

func withSearchPath(dsn, schema string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", EnvVar, err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return dsn + " search_path=" + schema, nil
}

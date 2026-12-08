/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package dbtest gives a test a database with the robust schema, built by the embedded migrations in a
// schema of its own that is dropped afterwards. Tests using it skip unless DATAPLANE_TEST_DSN names a
// Postgres whose user may create schemas.
package dbtest

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/migrations"
)

// EnvVar names the Postgres the database-backed tests use.
const EnvVar = "DATAPLANE_TEST_DSN"

var seq atomic.Int64

// Open returns a database whose search path is a new schema holding the migrated robust schema.
func Open(t testing.TB) *sql.DB {
	t.Helper()
	db := Scratch(t)
	if err := migrations.Apply(context.Background(), db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// Scratch returns a database whose search path is a new, empty schema.
func Scratch(t testing.TB) *sql.DB {
	t.Helper()
	dsn := os.Getenv(EnvVar)
	if dsn == "" {
		t.Skipf("%s not set; skipping database-backed test", EnvVar)
	}
	schema := fmt.Sprintf("dbtest_%d_%d", time.Now().UnixNano(), seq.Add(1))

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
	return db
}

// withSearchPath adds search_path to a URL or keyword/value DSN; lib/pq sends it as a run-time parameter.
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

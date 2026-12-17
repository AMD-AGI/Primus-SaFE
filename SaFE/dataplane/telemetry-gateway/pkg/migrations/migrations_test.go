/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrations_test

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	_ "github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/migrations"
)

func TestLoadReadsTheEmbeddedMigrations(t *testing.T) {
	ms, err := migrations.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].Version != 1 || ms[0].Name != "robust_schema" || !strings.Contains(ms[0].SQL, "CREATE TABLE IF NOT EXISTS device") {
		t.Fatalf("first migration = %d_%s", ms[0].Version, ms[0].Name)
	}
	for i := 1; i < len(ms); i++ {
		if ms[i].Version <= ms[i-1].Version {
			t.Errorf("migrations out of order: %d after %d", ms[i].Version, ms[i-1].Version)
		}
	}
}

func TestLoadOrdersByVersionAndRejectsBadNames(t *testing.T) {
	ms, err := migrations.LoadFS(fstest.MapFS{
		"sql/0010_later.sql":  {Data: []byte("SELECT 10")},
		"sql/0002_second.sql": {Data: []byte("SELECT 2")},
		"sql/README.md":       {Data: []byte("not a migration")},
		"sql/nested/x.sql":    {Data: []byte("in a directory")},
	}, "sql")
	if err != nil || len(ms) != 2 || ms[0].Version != 2 || ms[1].Name != "later" || ms[1].SQL != "SELECT 10" {
		t.Fatalf("LoadFS = %+v, %v", ms, err)
	}
	for name, files := range map[string]fstest.MapFS{
		"no version":     {"sql/init.sql": {}},
		"version zero":   {"sql/0000_zero.sql": {}},
		"no name":        {"sql/0001_.sql": {}},
		"shared version": {"sql/0001_a.sql": {}, "sql/1_b.sql": {}},
	} {
		if _, err := migrations.LoadFS(files, "sql"); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if _, err := migrations.LoadFS(fstest.MapFS{}, "missing"); err == nil {
		t.Error("a missing directory loaded")
	}
}

func version(t *testing.T, db *sql.DB) (max, rows int) {
	t.Helper()
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0), COUNT(*) FROM dataplane_schema_migrations`).Scan(&max, &rows); err != nil {
		t.Fatal(err)
	}
	return max, rows
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestApplyBuildsTheRobustSchemaOnceAndIsANoOpAfterwards(t *testing.T) {
	db := dbtest.Scratch(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := migrations.Apply(ctx, db); err != nil {
			t.Fatalf("apply, pass %d: %v", i+1, err)
		}
	}
	ms, _ := migrations.Load()
	if max, rows := version(t, db); max != ms[len(ms)-1].Version || rows != len(ms) {
		t.Errorf("version %d with %d rows, want %d with %d", max, rows, ms[len(ms)-1].Version, len(ms))
	}
	for _, table := range []string{"device", "workload_instance_device", "subject_relation", "alert_events", "node_statistic", "log_rule_matches"} {
		if !tableExists(t, db, table) {
			t.Errorf("table %s missing", table)
		}
	}
	for _, column := range []string{"containers", "pod_status"} {
		var dataType string
		if err := db.QueryRow(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'workload_instances' AND column_name = $1`, column).Scan(&dataType); err != nil || dataType != "jsonb" {
			t.Errorf("workload_instances.%s = %q, %v; want jsonb", column, dataType, err)
		}
	}
	for _, column := range [][2]string{
		{"gpu_hourly_stats", "no_data"}, {"workload_statistic", "current_utilization"}, {"workload_statistic", "current_updated_at"},
	} {
		var ok bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2)`, column[0], column[1]).Scan(&ok); err != nil || !ok {
			t.Errorf("column %s.%s missing (%v)", column[0], column[1], err)
		}
	}
}

func TestApplyRunsOnlyMigrationsNewerThanTheDatabase(t *testing.T) {
	db := dbtest.Scratch(t)
	ctx := context.Background()
	one := migrations.Migration{Version: 1, Name: "one", SQL: `CREATE TABLE t1 (id INT)`}
	two := migrations.Migration{Version: 2, Name: "two", SQL: `CREATE TABLE t2 (id INT)`}
	if err := migrations.ApplyMigrations(ctx, db, []migrations.Migration{one}); err != nil {
		t.Fatal(err)
	}
	// Re-running "one" would fail: t1 exists.
	if err := migrations.ApplyMigrations(ctx, db, []migrations.Migration{one, two}); err != nil {
		t.Fatal(err)
	}
	if max, rows := version(t, db); max != 2 || rows != 2 || !tableExists(t, db, "t2") {
		t.Errorf("version %d with %d rows", max, rows)
	}
	// An older image against a newer database starts without touching it.
	if err := migrations.ApplyMigrations(ctx, db, []migrations.Migration{one}); err != nil {
		t.Errorf("older image: %v", err)
	}
}

func TestAFailedMigrationLeavesNothingBehind(t *testing.T) {
	db := dbtest.Scratch(t)
	ctx := context.Background()
	err := migrations.ApplyMigrations(ctx, db, []migrations.Migration{
		{Version: 1, Name: "ok", SQL: `CREATE TABLE t1 (id INT)`},
		{Version: 2, Name: "broken", SQL: `CREATE TABLE t2 (id INT); SELECT no_such_column FROM t2`},
	})
	if err == nil || !strings.Contains(err.Error(), "migration 2_broken") {
		t.Fatalf("err = %v", err)
	}
	if max, _ := version(t, db); max != 1 || tableExists(t, db, "t2") {
		t.Errorf("version %d, t2 exists %v; want 1 and no t2", max, tableExists(t, db, "t2"))
	}
}

func TestConcurrentAppliesRunEachMigrationOnce(t *testing.T) {
	db := dbtest.Scratch(t)
	ms := []migrations.Migration{{Version: 1, Name: "one", SQL: `CREATE TABLE t1 (id INT)`}}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = migrations.ApplyMigrations(context.Background(), db, ms)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("apply %d: %v", i, err)
		}
	}
	if _, rows := version(t, db); rows != 1 {
		t.Errorf("version rows = %d, want 1", rows)
	}
}

func TestApplyLocksDownTheGrafanaRole(t *testing.T) {
	db := dbtest.Scratch(t)
	if _, err := db.Exec(`DO $$ BEGIN
	  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'robust-grafana') THEN CREATE ROLE "robust-grafana" LOGIN CREATEDB; END IF;
	END $$`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var createdb bool
	var config string
	if err := db.QueryRow(`SELECT rolcreatedb, array_to_string(rolconfig, ',') FROM pg_roles WHERE rolname = 'robust-grafana'`).Scan(&createdb, &config); err != nil {
		t.Fatal(err)
	}
	if createdb || !strings.Contains(config, "default_transaction_read_only=on") {
		t.Errorf("robust-grafana createdb=%v config=%q", createdb, config)
	}
}

// The database user may be the schema's owner without being a superuser; then the role attributes are
// left alone and the gateway still starts.
func TestApplyAsANonSuperuserWithTheGrafanaRolePresent(t *testing.T) {
	admin := dbtest.Scratch(t)
	if _, err := admin.Exec(`DO $$ BEGIN CREATE ROLE "robust-grafana" LOGIN CREATEDB;
	  EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$`); err != nil {
		t.Fatal(err)
	}
	db := dbtest.ScratchAs(t, "dataplane_test_owner")
	var super bool
	if err := db.QueryRow(`SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || super {
		t.Fatalf("connected as a superuser (%v, %v)", super, err)
	}
	if err := migrations.Apply(context.Background(), db); err != nil {
		t.Fatalf("Apply as a non-superuser: %v", err)
	}
	if !tableExists(t, db, "device") {
		t.Error("the schema was not built")
	}
}

func TestApplyFailsWithoutADatabase(t *testing.T) {
	db, err := sql.Open("postgres", "host=127.0.0.1 port=1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := migrations.Apply(context.Background(), db); err == nil {
		t.Error("Apply succeeded without a database")
	}
}

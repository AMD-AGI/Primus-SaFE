/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	shareddb "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/db"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
)

func testServerConfig(t *testing.T) *Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Server.Port = 0
	cfg.Devices.Port = 0
	cfg.Cache.ReconcileInterval = time.Hour
	cfg.Topology.Enabled = true
	cfg.Topology.Interval = time.Hour
	cfg.Metrics.ForwardURL = "http://127.0.0.1:1/api/v1/write"
	t.Setenv("STORE_TOKEN", "store-token")
	cfg.Logs.Store.Enabled = true
	cfg.Logs.Store.OpenSearchURL = "http://127.0.0.1:1"
	cfg.Logs.Store.ServiceToken = "${STORE_TOKEN}"
	return cfg
}

func closedDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", "host=127.0.0.1 port=1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	return db
}

func TestServerMigratesServesAndStops(t *testing.T) {
	db := dbtest.Scratch(t)
	s := newServer(testServerConfig(t), shareddb.Attach(db))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.QueryRow(`SELECT MAX(version) FROM dataplane_schema_migrations`).Scan(&version); err != nil || version < 1 {
		t.Errorf("schema version %d, %v: Start did not migrate", version, err)
	}
	for _, path := range []string{"/healthz", "/readyz", "/api/v1/cache/stats", "/metrics", "/api/v1/metrics/stats", "/api/v1/logs/stats"} {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/logs/store", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/v1/logs/store without a token = %d, want 401", rec.Code)
	}
	if s.grpcServer == nil {
		t.Error("the device gRPC server did not start")
	}
	cancel()
	s.Stop()
}

func TestServerStartFailsWhenTheMigrationDoes(t *testing.T) {
	s := newServer(testServerConfig(t), shareddb.Attach(closedDB(t)))
	if err := s.Start(context.Background()); err == nil {
		t.Fatal("Start served without a migrated database")
	}
}

func TestServerStartFailsWhenTheDevicePortIsTaken(t *testing.T) {
	db := dbtest.Scratch(t)
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg := testServerConfig(t)
	cfg.Devices.Port = taken.Addr().(*net.TCPAddr).Port
	s := newServer(cfg, shareddb.Attach(db))
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err == nil {
		t.Error("Start ignored a taken device port")
	}
	cancel()
	s.Stop()
}

func TestNewServerFailsWithoutADatabase(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.Database.Host, cfg.Database.Port = "127.0.0.1", 1
	if _, err := NewServer(cfg); err == nil {
		t.Fatal("NewServer succeeded without a database")
	}
}

func TestDatabaseDSNQuotesEveryValue(t *testing.T) {
	t.Setenv("DB_PASSWORD", `ab'c d\x`)
	d := DatabaseConfig{Host: "db", Port: 5432, User: "robust", Password: "${DB_PASSWORD}", DBName: "robust", SSLMode: "require"}
	if got, want := d.DSN(), `host='db' port=5432 user='robust' password='ab\'c d\\x' dbname='robust' sslmode='require'`; got != want {
		t.Errorf("DSN() = %s, want %s", got, want)
	}
	if _, err := pq.NewConnector(d.DSN()); err != nil {
		t.Errorf("lib/pq rejected the DSN: %v", err)
	}
	d.Password = "literal"
	if got := d.DSN(); !strings.Contains(got, "password='literal' ") {
		t.Errorf("DSN() = %q", got)
	}
}
func TestCacheConfigCarriesTheBindingSettings(t *testing.T) {
	c := CacheConfig{BindingQueryURL: "http://vm/api/v1/query", BindingMetric: "autopilot_gpu_pod_binding", BindingMaxStale: time.Minute}
	b := c.bindingConfig()
	if b.QueryURL != c.BindingQueryURL || b.Metric != c.BindingMetric || b.MaxStale != time.Minute {
		t.Errorf("bindingConfig() = %+v", b)
	}
}

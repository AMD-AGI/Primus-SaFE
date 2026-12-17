/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigOverridesTheDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "database:\n  host: db\n  user: tc\n  dbname: robust\nwandb:\n  enabled: false\ninference:\n  scrape_interval: 1m\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Database.Host != "db" || cfg.Database.Port != 5432 || cfg.Database.SSLMode != "require" || cfg.WandB.Enabled ||
		!cfg.LogParser.Enabled || cfg.Inference.ScrapeInterval != time.Minute || cfg.Inference.SyncInterval != 30*time.Second ||
		cfg.Server.MaxBodyBytes != 8<<20 || cfg.Server.MaxConcurrentIngest != 4 || cfg.Inference.Retention != 7*24*time.Hour {
		t.Errorf("config %+v", cfg)
	}
	for _, body := range []string{"database:\n  host: db\n", "database: [", ""} {
		if _, err := LoadConfig(writeConfig(t, body)); err == nil {
			t.Errorf("%q was accepted", body)
		}
	}
	// A duration the workers cannot run with is refused, naming the field; a disabled worker's is not
	// read, and a retention of 0 keeps the rows.
	const db = "database:\n  host: db\n  user: tc\n  dbname: robust\n"
	for body, field := range map[string]string{
		db + "log_parser:\n  reload_interval: 0s\n":  "log_parser.reload_interval",
		db + "inference:\n  scrape_interval: 0s\n":   "inference.scrape_interval",
		db + "inference:\n  scrape_timeout: 0s\n":    "inference.scrape_timeout",
		db + "inference:\n  sync_interval: -1s\n":    "inference.sync_interval",
		db + "inference:\n  retention: -1h\n":        "inference.retention",
		db + "server:\n  max_body_bytes: 0\n":        "server.max_body_bytes",
		db + "server:\n  max_concurrent_ingest: 0\n": "server.max_concurrent_ingest",
	} {
		if _, err := LoadConfig(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%q: %v", body, err)
		}
	}
	for _, body := range []string{
		db + "log_parser:\n  enabled: false\n  reload_interval: 0s\n",
		db + "inference:\n  enabled: false\n  scrape_interval: 0s\n",
		db + "inference:\n  retention: \"0\"\n",
	} {
		if _, err := LoadConfig(writeConfig(t, body)); err != nil {
			t.Errorf("%q: %v", body, err)
		}
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestDSNQuotesEveryValueAndReadsThePasswordFromTheEnvironment(t *testing.T) {
	d := DatabaseConfig{Host: "db", Port: 5432, User: "tc", Password: `p a'ss\`, DBName: "robust", SSLMode: "require"}
	if got := d.DSN(); got != `host='db' port=5432 user='tc' password='p a\'ss\\' dbname='robust' sslmode='require'` {
		t.Errorf("DSN %s", got)
	}
	t.Setenv("DB_PASSWORD", "from-env")
	d.Password = ""
	if !strings.Contains(d.DSN(), "password='from-env'") {
		t.Errorf("DSN %s", d.DSN())
	}
}

func testServer(t *testing.T, mutate func(*Config)) (*Server, http.Handler, context.CancelFunc) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Inference.SyncInterval = time.Hour
	cfg.Inference.ScrapeInterval = time.Hour
	cfg.Server.MaxBodyBytes = 1 << 10
	if mutate != nil {
		mutate(cfg)
	}
	s := newServer(cfg, dbtest.Open(t))
	ctx, cancel := context.WithCancel(context.Background())
	h := s.routes(ctx)
	t.Cleanup(func() {
		cancel()
		s.wg.Wait()
	})
	return s, h, cancel
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestRoutesServeTheEnabledCollection(t *testing.T) {
	s, h, _ := testServer(t, nil)
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/api/v1/logs/training", `{"logs":[{"workload_uid":"w1","message":"x"}]}`, http.StatusOK},
		{http.MethodGet, "/api/v1/logs/stats", "", http.StatusOK},
		{http.MethodPost, "/api/v1/wandb/logs", `{"workload_uid":"w1","logs":[{"step":1,"data":{"loss":1}}]}`, http.StatusOK},
		{http.MethodPost, "/api/v1/wandb/metrics", `{"workload_uid":"w1","metrics":[]}`, http.StatusOK},
		{http.MethodGet, "/api/v1/wandb/stats", "", http.StatusOK},
		{http.MethodGet, "/metrics", "", http.StatusOK},
		{http.MethodGet, "/healthz", "", http.StatusOK},
		{http.MethodGet, "/readyz", "", http.StatusOK},
		{http.MethodGet, "/api/v1/logs/training", "", http.StatusMethodNotAllowed},
		// A body over max_body_bytes is answered 413, on each ingest route.
		{http.MethodPost, "/api/v1/logs/training", `{"logs":[{"message":"` + strings.Repeat("x", 2<<10) + `"}]}`, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/api/v1/wandb/logs", `{"workload_uid":"w1","logs":[{"step":1,"data":{"x":"` + strings.Repeat("x", 2<<10) + `"}}]}`, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/api/v1/wandb/metrics", `{"workload_uid":"w1","metrics":["` + strings.Repeat("x", 2<<10) + `"]}`, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/api/v1/logs/training", `{"logs":`, http.StatusBadRequest},
	} {
		if rec := serve(h, tc.method, tc.path, tc.body); rec.Code != tc.status {
			t.Errorf("%s %s: status %d, want %d (%s)", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
		}
	}
	_ = s.db.Close()
	if rec := serve(h, http.MethodGet, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz with Postgres closed: %d", rec.Code)
	}
}

func TestRoutesLeaveOutDisabledCollection(t *testing.T) {
	_, h, _ := testServer(t, func(c *Config) {
		c.LogParser.Enabled, c.WandB.Enabled, c.Inference.Enabled = false, false, false
	})
	for _, path := range []string{"/api/v1/logs/training", "/api/v1/wandb/logs", "/metrics"} {
		method := http.MethodPost
		if path == "/metrics" {
			method = http.MethodGet
		}
		if rec := serve(h, method, path, `{}`); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", path, rec.Code)
		}
	}
}

func TestStartServesUntilStop(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.Port = 0
	cfg.LogParser.Enabled, cfg.WandB.Enabled, cfg.Inference.Enabled = false, false, false
	s := newServer(cfg, dbtest.Open(t))
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + s.listener.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("healthz %d", resp.StatusCode)
	}
	cancel()
	s.Stop()

	busy := newServer(&Config{Server: ServerConfig{Port: -1}}, nil)
	if err := busy.Start(context.Background()); err == nil {
		t.Error("an invalid port was listened on")
	}
}

func TestNewServerNeedsAReachablePostgres(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Database = DatabaseConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "d", SSLMode: "disable"}
	if _, err := NewServer(cfg); err == nil {
		t.Error("an unreachable Postgres was accepted")
	}
	if os.Getenv(dbtest.EnvVar) == "" {
		t.Skip("no Postgres to connect to")
	}
	db := dbtest.Open(t)
	var host, user, name string
	var port int
	if err := db.QueryRow(`SELECT inet_server_addr()::text, current_user, current_database(), inet_server_port()`).Scan(&host, &user, &name, &port); err != nil {
		t.Skip(err)
	}
	cfg.Database = DatabaseConfig{Host: strings.TrimSuffix(host, "/32"), Port: port, User: user, Password: os.Getenv("PGPASSWORD"),
		DBName: name, SSLMode: "disable", MaxOpenConns: 2, MaxIdleConns: 1}
	if s, err := NewServer(cfg); err == nil {
		s.Stop()
	} else {
		t.Logf("connecting with the test DSN's parts: %v", err)
	}
}

// The ingest routes share max_concurrent_ingest slots; a request past them is answered 503 at once.
func TestLimitConcurrentAnswers503PastTheSlots(t *testing.T) {
	slots := make(chan struct{}, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	h := limitConcurrent(slots, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
	}))
	done := make(chan int)
	go func() { done <- serve(h, http.MethodPost, "/", "").Code }()
	<-entered
	rec := serve(h, http.MethodPost, "/", "")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("past the slots: %d %v", rec.Code, rec.Header())
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("the request in the slot: %d", code)
	}
	if len(slots) != 0 {
		t.Error("the slot was not given back")
	}
}

type countingSyncer struct{ n atomic.Int32 }

func (c *countingSyncer) SyncTargetsFromDB(context.Context) { c.n.Add(1) }

func TestSyncTargetsRunsAtOnceAndOnTheInterval(t *testing.T) {
	var c countingSyncer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		syncTargets(ctx, &c, 5*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for c.n.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatal("the targets were not synced on the interval")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

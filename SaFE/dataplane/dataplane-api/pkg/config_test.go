/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/api"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "{}"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Postgres.Timeout.D() != 25*time.Second || cfg.OpenSearch.Timeout.D() != 25*time.Second || cfg.VictoriaMetrics.Timeout.D() != 25*time.Second {
		t.Errorf("store timeouts = %v %v %v, want 25s each, under the client's 30s",
			cfg.Postgres.Timeout.D(), cfg.OpenSearch.Timeout.D(), cfg.VictoriaMetrics.Timeout.D())
	}
	if cfg.Server.WriteTimeout.D() <= 25*time.Second {
		t.Errorf("write timeout %v does not outlast the store timeouts", cfg.Server.WriteTimeout.D())
	}
	a := cfg.apiConfig()
	if a.RateLimits.Default.RPS != 20 || a.RateLimits.Callers[api.CallerDebugAgent].RPS != 5 {
		t.Errorf("rate limits = %+v", a.RateLimits)
	}
	want := map[string]string{"container": "node-", "kernel": "dmesg-", "event": "k8s-event-", "service": "service-", "process": "process-events-"}
	for kind, prefix := range want {
		if a.Logs.Kinds[kind].Prefix != prefix {
			t.Errorf("%s prefix = %q, want %q", kind, a.Logs.Kinds[kind].Prefix, prefix)
		}
	}
	if a.Logs.Kinds["process"].MaxRange != 14*24*time.Hour || a.Retention[api.ClassWorkloadRecords] != 0 {
		t.Errorf("process max range %v, workload records retention %v", a.Logs.Kinds["process"].MaxRange, a.Retention[api.ClassWorkloadRecords])
	}
	if a.GPUWindowMetric != api.DefaultGPUWindowMetric {
		t.Errorf("metric = %q", a.GPUWindowMetric)
	}
}

func TestLoadConfig(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
server:
  port: 9000
  write_timeout: 1m
rate_limit:
  default: {rps: 50, burst: 100}
  callers:
    grafana: {rps: 2, burst: 4}
postgres:
  host: db.example
  timeout: 10s
opensearch:
  url: https://logs.example:9200
  indices:
    container: {prefix: "fluentbit-", max_range: 7d}
victoriametrics:
  url: http://vm.example/select/0/prometheus
retention:
  metrics: 90d
  k8s_events: 2160h
readiness:
  required_stores: [postgres]
`))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.apiConfig()
	if cfg.Server.Port != 9000 || cfg.Server.WriteTimeout.D() != time.Minute || cfg.Postgres.Timeout.D() != 10*time.Second {
		t.Errorf("server %+v postgres timeout %v", cfg.Server, cfg.Postgres.Timeout.D())
	}
	if a.RateLimits.Default.RPS != 50 || a.RateLimits.Callers["grafana"].Burst != 4 || a.RateLimits.Callers[api.CallerDebugAgent].RPS != 5 {
		t.Errorf("rate limits = %+v", a.RateLimits)
	}
	if c := a.Logs.Kinds["container"]; c.Prefix != "fluentbit-" || c.MaxRange != 7*24*time.Hour || a.Logs.Kinds["kernel"].Prefix != "dmesg-" {
		t.Errorf("indices = %+v", a.Logs.Kinds)
	}
	if a.Retention[api.ClassMetrics] != 90*24*time.Hour || api.FormatDuration(a.Retention[api.ClassK8sEvents]) != "90d" {
		t.Errorf("retention = %v", a.Retention)
	}
	if len(a.RequiredStores) != 1 || a.RequiredStores[0] != "postgres" {
		t.Errorf("required stores = %v", a.RequiredStores)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"gpu_window: {metric: 'x{a=\"b\"}'}", "not a metric name"},
		{"rate_limit: {default: {rps: 0}}", "rps must be positive"},
		{"rate_limit: {callers: {grafana: {rps: -1}}}", "grafana.rps"},
		{"opensearch: {indices: {audit: {prefix: a-}}}", "not a log kind"},
		{"retention: {forever: 1d}", "not a data class"},
		{"readiness: {required_stores: [mysql]}", "not a store"},
		{"postgres: {timeout: soon}", "duration"},
		{"server: {port: 0}", "not a port"},
	} {
		_, err := LoadConfig(writeConfig(t, tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one mentioning %q", tc.yaml, err, tc.want)
		}
	}
}

func TestSecretsComeFromTheEnvironment(t *testing.T) {
	t.Setenv("DB_PASSWORD", `p a'ss\word`)
	t.Setenv("OPENSEARCH_USERNAME", "reader")
	cfg := DefaultConfig()
	dsn := cfg.Postgres.DSN()
	if !strings.Contains(dsn, `password='p a\'ss\\word'`) {
		t.Errorf("dsn = %s, want the password from DB_PASSWORD, quoted", dsn)
	}
	parsed, err := pq.NewConfig(dsn)
	if err != nil {
		t.Fatalf("the driver rejects the DSN: %v", err)
	}
	if parsed.Password != `p a'ss\word` || parsed.ApplicationName != "dataplane-api" || parsed.Runtime["default_transaction_read_only"] != "on" {
		t.Errorf("driver config = password %q, application %q, runtime %v; want read-only sessions",
			parsed.Password, parsed.ApplicationName, parsed.Runtime)
	}
	if got := resolveEnv(cfg.OpenSearch.Username); got != "reader" {
		t.Errorf("username = %q", got)
	}
	if got := resolveEnv("literal"); got != "literal" {
		t.Errorf("a literal resolved to %q", got)
	}
}

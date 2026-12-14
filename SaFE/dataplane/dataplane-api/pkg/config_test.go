/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"fmt"
	"net"
	"net/http"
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
	if a.MaxInFlight != 64 {
		t.Errorf("max in flight = %d, want 64", a.MaxInFlight)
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
	if a.RequestTimeout != 28*time.Second || a.RequestTimeout >= cfg.Server.WriteTimeout.D() {
		t.Errorf("request timeout = %v, want 28s, under the write timeout", a.RequestTimeout)
	}
	if a.Logs.SearchTimeout != 20*time.Second {
		t.Errorf("search timeout = %v, want 5s under the store timeout", a.Logs.SearchTimeout)
	}
	if cfg.OpenSearch.MaxResponseBytes != 16<<20 || cfg.Server.PrometheusPort != 0 {
		t.Errorf("max response %d, prometheus port %d", cfg.OpenSearch.MaxResponseBytes, cfg.Server.PrometheusPort)
	}
}

func TestSearchTimeout(t *testing.T) {
	for store, want := range map[time.Duration]time.Duration{
		0: 0, 3 * time.Second: 3 * time.Second, 6 * time.Second: time.Second, 25 * time.Second: 20 * time.Second,
	} {
		if got := searchTimeout(store); got != want {
			t.Errorf("searchTimeout(%v) = %v, want %v", store, got, want)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestServerStartsBothListenersAndStops(t *testing.T) {
	port, prom := freePort(t), freePort(t)
	cfg, err := LoadConfig(writeConfig(t, fmt.Sprintf("server: {port: %d, prometheus_port: %d}\n", port, prom)))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]int{
		fmt.Sprintf("http://127.0.0.1:%d/healthz", port):                http.StatusOK,
		fmt.Sprintf("http://127.0.0.1:%d/healthz", prom):                http.StatusOK,
		fmt.Sprintf("http://127.0.0.1:%d/dataplane/v1/retention", prom): http.StatusNotFound,
	} {
		resp, err := http.Get(target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", target, resp.StatusCode, want)
		}
	}
	again, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "listen on") {
		t.Errorf("a port in use: %v", err)
	}
	s.Stop()
	if _, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port)); err == nil {
		t.Error("the server still answers after Stop")
	}
}

func TestNewServerServesThePrometheusRoutesOnTheirOwnPort(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "server: {port: 18080, prometheus_port: 18081}\nvictoriametrics: {url: http://vm.example}\n"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(s.servers()); got != 2 || s.prometheus.Addr != ":18081" {
		t.Errorf("%d servers, prometheus on %v", got, s.prometheus)
	}
	cfg.OpenSearch.URL, cfg.OpenSearch.CAFile = "https://logs.example", "/missing/ca.crt"
	if _, err := NewServer(cfg); err == nil || !strings.Contains(err.Error(), "read the OpenSearch CA") {
		t.Errorf("a CA that cannot be read: %v", err)
	}
}

func TestLoadConfig(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
server:
  port: 9000
  write_timeout: 1m
  max_in_flight: 16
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
	if a.MaxInFlight != 16 {
		t.Errorf("max in flight = %d, want 16", a.MaxInFlight)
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
		{"server: {max_in_flight: 0}", "max_in_flight must be positive"},
		{"server: {max_in_flight: -1}", "max_in_flight must be positive"},
		{"opensearch: {indices: {audit: {prefix: a-}}}", "not a log kind"},
		{"retention: {forever: 1d}", "not a data class"},
		{"readiness: {required_stores: [mysql]}", "not a store"},
		{"postgres: {timeout: soon}", "duration"},
		{"server: {port: 0}", "not a port"},
		{"server: {prometheus_port: 8080}", "not a port other than server.port"},
		{"server: {prometheus_port: 70000}", "not a port other than server.port"},
		{"server: {request_timeout: 40s}", "must be positive and below server.write_timeout"},
		{"server: {request_timeout: 0s}", "must be positive and below server.write_timeout"},
		{"opensearch: {indices: {kernel: {prefix: dmesg-}}}", "opensearch.indices.kernel needs a prefix and a positive max_range"},
		{"opensearch: {indices: {kernel: {max_range: 7d}}}", "opensearch.indices.kernel needs a prefix and a positive max_range"},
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

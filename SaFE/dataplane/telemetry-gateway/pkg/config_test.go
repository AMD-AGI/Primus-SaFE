/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// A deployment that says nothing about the raw forward must keep getting it:
// for a gateway that is the only path into storage, losing it loses every
// series no workload claims.
func TestRawForwardIsOnWhenTheConfigIsSilent(t *testing.T) {
	path := writeConfig(t, `
metrics:
  enabled: true
  forward_url: "http://vm:8428/api/v1/write"
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Metrics.ForwardRaw {
		t.Error("ForwardRaw = false, want true when unset")
	}
	if !cfg.Metrics.handlerOptions().ForwardRaw {
		t.Error("handlerOptions did not carry ForwardRaw")
	}
}

// Only a deployment whose vmagent already writes the same series to the same
// store may turn it off, and it has to say so explicitly.
func TestRawForwardCanBeTurnedOff(t *testing.T) {
	path := writeConfig(t, `
metrics:
  enabled: true
  forward_url: "http://vm:8428/api/v1/write"
  forward_raw: false
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Metrics.ForwardRaw {
		t.Error("ForwardRaw = true, want false when set to false")
	}
	if cfg.Metrics.handlerOptions().ForwardRaw {
		t.Error("handlerOptions did not carry ForwardRaw=false")
	}
}

// The store route writes into the log index, so a config that says nothing
// about it must leave it off and carry the documented limits.
func TestLogsStoreIsOffByDefault(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "logs:\n  enabled: true\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := cfg.Logs.Store
	if s.Enabled || s.OfferToSinks || s.OpenSearchInsecureSkipVerify || s.IndexPrefix != "node" || s.MaxBodyBytes != 8<<20 || s.MaxInFlight != 4 || s.BulkTimeout != 30*time.Second {
		t.Errorf("defaults = %+v", s)
	}
}

func TestLogsStoreBlockResolvesSecretsFromEnv(t *testing.T) {
	t.Setenv("STORE_TOKEN", " tok ")
	t.Setenv("OS_PASSWORD", "pw")
	cfg, err := LoadConfig(writeConfig(t, `
logs:
  enabled: true
  store:
    enabled: true
    opensearch_url: "https://os:9200"
    opensearch_username: "writer"
    opensearch_password: "${OS_PASSWORD}"
    service_token: "${STORE_TOKEN}"
    index_prefix: "vk"
    max_body_bytes: 1024
    max_in_flight: 2
    bulk_timeout: 5s
    offer_to_sinks: true
    opensearch_insecure_skip_verify: true
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := cfg.Logs.Store
	if !s.Enabled || !s.OfferToSinks || s.OpenSearchURL != "https://os:9200" || s.OpenSearchUsername != "writer" {
		t.Errorf("store = %+v", s)
	}
	o := s.options()
	if o.Token != "tok" || o.Password != "pw" || o.IndexPrefix != "vk" || o.MaxBodyBytes != 1024 || o.MaxInFlight != 2 || o.BulkTimeout != 5*time.Second || !o.InsecureSkipVerify {
		t.Errorf("options = %+v", o)
	}
}

// The chart's cache and pods blocks load as written; a config without them
// keeps the 20-second reread, the 30-second poll and the informer off.
func TestCacheAndPodsConfig(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
cache:
  reconcile_interval: "5m"
  poll_interval: "0s"
  binding_query_url: "http://vmselect-dataplane.primus-safe-dataplane.svc:8481/select/0/prometheus/api/v1/query"
pods:
  enabled: true
  gpu_resource: "amd.com/gpu"
  workers: 2
  reconcile_interval: "1m"
`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Cache.ReconcileInterval != 5*time.Minute || cfg.Cache.PollInterval != 0 || cfg.Cache.bindingConfig().QueryURL == "" {
		t.Errorf("cache = %+v", cfg.Cache)
	}
	if o := cfg.Pods.options(); !cfg.Pods.Enabled || o.GPUResource != "amd.com/gpu" || o.Workers != 2 || o.ReconcileInterval != time.Minute {
		t.Errorf("pods = %+v", cfg.Pods)
	}

	cfg, err = LoadConfig(writeConfig(t, "metrics:\n  enabled: true\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Cache.reconcileInterval(cfg.Pods.Enabled) != 20*time.Second || cfg.Cache.PollInterval != 30*time.Second || cfg.Pods.Enabled ||
		cfg.Cache.BindingQueryURL != "" {
		t.Errorf("defaults: cache %+v pods %+v", cfg.Cache, cfg.Pods)
	}
}

// Unset, the cache's reconcile is 5m with the Pod informer on and 20s, as it was, without; the old
// refresh_interval key still counts when reconcile_interval is unset.
func TestCacheReconcileInterval(t *testing.T) {
	for _, tc := range []struct {
		config    string
		podEvents bool
		want      time.Duration
	}{
		{config: "pods:\n  enabled: true\n", podEvents: true, want: 5 * time.Minute},
		{config: "pods:\n  enabled: false\n", want: 20 * time.Second},
		{config: "cache:\n  refresh_interval: 45s\n", want: 45 * time.Second},
		{config: "cache:\n  refresh_interval: 45s\n  reconcile_interval: 2m\n", want: 2 * time.Minute},
		{config: "cache:\n  reconcile_interval: 1m\n", podEvents: true, want: time.Minute},
	} {
		cfg, err := LoadConfig(writeConfig(t, tc.config))
		if err != nil {
			t.Fatalf("load %q: %v", tc.config, err)
		}
		if got := cfg.Cache.reconcileInterval(tc.podEvents); got != tc.want {
			t.Errorf("%q: reconcile %v, want %v", tc.config, got, tc.want)
		}
	}
}

// A token written inline would end up in the ConfigMap; it counts as unset,
// which keeps the route off.
func TestLogsStoreIgnoresInlineToken(t *testing.T) {
	t.Setenv("STORE_TOKEN", "")
	for _, tok := range []string{"inline-secret", "${STORE_TOKEN}"} {
		if got := (LogsStoreConfig{ServiceToken: tok}).ResolvedServiceToken(); got != "" {
			t.Errorf("ResolvedServiceToken(%q) = %q, want empty", tok, got)
		}
	}
}

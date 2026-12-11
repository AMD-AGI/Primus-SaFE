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

	"github.com/lib/pq"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigKeepsDefaultsForUnsetFields(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "database:\n  host: db\n  user: u\n  dbname: d\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 8085 || cfg.Buffer.MaxSize != 500 || cfg.Buffer.FlushInterval != 10 {
		t.Errorf("server and buffer defaults = %+v %+v", cfg.Server, cfg.Buffer)
	}
	if cfg.Retention.MaxAgeDays != 30 || cfg.Retention.IntervalMinutes != 60 {
		t.Errorf("retention defaults = %+v", cfg.Retention)
	}
	if cfg.Database.Host != "db" || cfg.Database.Port != 5432 || cfg.Database.SSLMode != "require" {
		t.Errorf("database = %+v", cfg.Database)
	}
	if !cfg.Pods.Enabled {
		t.Error("the pod watch is off by default")
	}
}

func TestLoadConfigOverridesDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `namespaces: [team-a, team-b]
server:
  port: 9000
buffer:
  max_size: 50
  flush_interval_seconds: 3
retention:
  max_age_days: 0
database:
  port: 6432
  sslmode: disable
pods:
  enabled: false
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pods.Enabled {
		t.Error("pods.enabled: false is ignored")
	}
	if len(cfg.Namespaces) != 2 || cfg.Server.Port != 9000 || cfg.Buffer.MaxSize != 50 || cfg.Buffer.FlushInterval != 3 {
		t.Errorf("config = %+v", cfg)
	}
	if cfg.Retention.MaxAgeDays != 0 || cfg.Retention.IntervalMinutes != 60 {
		t.Errorf("retention = %+v", cfg.Retention)
	}
	if cfg.Database.Port != 6432 || cfg.Database.SSLMode != "disable" {
		t.Errorf("database = %+v", cfg.Database)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.yaml")); err == nil || !strings.Contains(err.Error(), "read config") {
		t.Errorf("missing file: %v", err)
	}
	if _, err := LoadConfig(writeConfig(t, "server: [not, a, map]\n")); err == nil || !strings.Contains(err.Error(), "parse config") {
		t.Errorf("bad yaml: %v", err)
	}
}

func TestDSNTakesThePasswordFromTheEnvironmentWhenUnset(t *testing.T) {
	d := DatabaseConfig{Host: "db", Port: 5432, User: "u", DBName: "d", SSLMode: "require"}
	t.Setenv("DB_PASSWORD", "from-env")
	if got, want := d.DSN(), "host='db' port=5432 user='u' password='from-env' dbname='d' sslmode='require'"; got != want {
		t.Errorf("DSN() = %q, want %q", got, want)
	}
	d.Password = "from-config"
	if got := d.DSN(); !strings.Contains(got, "password='from-config' ") {
		t.Errorf("DSN() = %q, want the configured password", got)
	}
}

func TestDSNQuotesAPasswordWithSpacesQuotesAndBackslashes(t *testing.T) {
	d := DatabaseConfig{Host: "db", Port: 5432, User: "u", Password: `ab'c d\x`, DBName: "d", SSLMode: "disable"}
	if got, want := d.DSN(), `host='db' port=5432 user='u' password='ab\'c d\\x' dbname='d' sslmode='disable'`; got != want {
		t.Errorf("DSN() = %s, want %s", got, want)
	}
	if _, err := pq.NewConnector(d.DSN()); err != nil {
		t.Errorf("lib/pq rejected the DSN: %v", err)
	}
}

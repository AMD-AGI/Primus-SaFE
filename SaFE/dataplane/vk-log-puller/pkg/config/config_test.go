/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv(TokenFileEnv, "")
	c, err := Load(write(t, "storeURL: https://gw/api/v1/logs/store\ntokenFile: /var/run/push/token\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.SpoolMaxBytes != 512<<20 || c.RateLimitPerSec != 2000 || c.BatchMaxLines != 500 || c.BatchMaxBytes != 4<<20 ||
		c.BatchMaxWait != 2*time.Second || c.MetricsAddr != ":9102" || c.VKNodeLabel != "type=virtual-kubelet" ||
		c.SpoolDir != DefaultSpoolDir || c.CheckpointDir != DefaultCheckpointDir {
		t.Errorf("defaults not applied: %+v", c)
	}
	if len(c.Namespaces) != 0 {
		t.Errorf("namespaces = %v, want all", c.Namespaces)
	}
	if c.InsecureSkipVerify {
		t.Error("insecureSkipVerify default = true, want false")
	}
}

func TestLoadValues(t *testing.T) {
	t.Setenv(TokenFileEnv, "")
	c, err := Load(write(t, `
storeURL: https://gw/store
tokenFile: /t
spoolDir: /spool
spoolMaxBytes: 1024
namespaces: [a, b]
rateLimitPerSec: 10
batchMaxLines: 5
batchMaxBytes: 65536
batchMaxWait: 500ms
checkpointDir: /ckpt
metricsAddr: ":9999"
vkNodeLabel: kind=vk
insecureSkipVerify: true
`))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		StoreURL: "https://gw/store", TokenFile: "/t", SpoolDir: "/spool", SpoolMaxBytes: 1024,
		Namespaces: []string{"a", "b"}, RateLimitPerSec: 10, BatchMaxLines: 5, BatchMaxBytes: 65536,
		BatchMaxWait: 500 * time.Millisecond, CheckpointDir: "/ckpt", MetricsAddr: ":9999", VKNodeLabel: "kind=vk",
		InsecureSkipVerify: true,
	}
	if !reflect.DeepEqual(*c, want) {
		t.Errorf("got %+v, want %+v", *c, want)
	}
}

func TestLoadTokenFileEnv(t *testing.T) {
	t.Setenv(TokenFileEnv, "/from/env")
	c, err := Load(write(t, "storeURL: https://gw/store\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenFile != "/from/env" {
		t.Errorf("TokenFile = %q", c.TokenFile)
	}
	c, err = Load(write(t, "storeURL: https://gw/store\ntokenFile: /from/file\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.TokenFile != "/from/env" {
		t.Errorf("env did not override the file: %q", c.TokenFile)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Setenv(TokenFileEnv, "")
	tests := map[string]string{
		"no store url":   "tokenFile: /t\n",
		"no token":       "storeURL: https://gw/store\n",
		"negative spool": "storeURL: u\ntokenFile: /t\nspoolMaxBytes: -1\n",
		"negative wait":  "storeURL: u\ntokenFile: /t\nbatchMaxWait: -1s\n",
		"bad yaml":       "storeURL: [\n",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(write(t, body)); err == nil {
				t.Error("want an error")
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: want an error")
	}
}

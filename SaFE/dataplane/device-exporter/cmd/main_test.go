/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/gpumem"
)

func TestEnvironmentHelpers(t *testing.T) {
	t.Setenv("DE_TEST_STR", "value")
	t.Setenv("DE_TEST_INT", "42")
	t.Setenv("DE_TEST_BAD", "x")
	if getEnvOrDefault("DE_TEST_STR", "d") != "value" || getEnvOrDefault("DE_TEST_UNSET", "d") != "d" {
		t.Error("getEnvOrDefault")
	}
	if getEnvOrDefaultInt("DE_TEST_INT", 1) != 42 || getEnvOrDefaultInt("DE_TEST_BAD", 1) != 1 || getEnvOrDefaultInt("DE_TEST_UNSET", 1) != 1 {
		t.Error("getEnvOrDefaultInt")
	}
	t.Setenv("NODE_NAME", "node-a")
	if resolveNodeName() != "node-a" {
		t.Error("resolveNodeName with NODE_NAME")
	}
	t.Setenv("NODE_NAME", "")
	if host, _ := os.Hostname(); resolveNodeName() != host {
		t.Error("resolveNodeName without NODE_NAME")
	}
}

func TestSetupLogging(t *testing.T) {
	defer slog.SetDefault(slog.Default())
	for level, want := range map[string]slog.Level{"debug": slog.LevelDebug, "warn": slog.LevelWarn, "error": slog.LevelError, "other": slog.LevelInfo} {
		setupLogging(level)
		if !slog.Default().Enabled(context.Background(), want) || (want > slog.LevelDebug && slog.Default().Enabled(context.Background(), want-1)) {
			t.Errorf("setupLogging(%q) did not set %v", level, want)
		}
	}
}

func TestMuxServesProbesAndMetrics(t *testing.T) {
	get := func(mux *http.ServeMux, path string) (int, string) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}

	store := gpumem.NewStore("node-a")
	store.Set(gpumem.Snapshot{Containers: []gpumem.ContainerUsage{{
		Address:   "0000:05:00.0",
		Container: gpumem.Container{PodUID: "uid-1", Namespace: "team", Pod: "train-0", Name: "main"},
		Bytes:     1 << 30,
		Top:       []gpumem.ProcessUsage{{ContainerPID: 7, Binary: "python3", Bytes: 1 << 30}},
	}}})
	mux := newMux(store)
	for path, want := range map[string]string{"/health": "OK", "/ready": "Ready"} {
		if code, body := get(mux, path); code != http.StatusOK || body != want {
			t.Errorf("%s = %d %q", path, code, body)
		}
	}
	code, body := get(mux, "/metrics")
	if code != http.StatusOK ||
		!strings.Contains(body, `gpu_container_vram_bytes{address="0000:05:00.0",container="main",namespace="team",node="node-a",pod="train-0",pod_uid="uid-1"} 1.073741824e+09`) ||
		!strings.Contains(body, `gpu_process_vram_bytes{address="0000:05:00.0",binary="python3",container="main",container_pid="7",namespace="team",node="node-a",pod="train-0",pod_uid="uid-1"} 1.073741824e+09`) {
		t.Errorf("/metrics = %d\n%s", code, body)
	}

	// Off: /metrics answers, with nothing in it.
	if code, body := get(newMux(nil), "/metrics"); code != http.StatusOK || strings.Contains(body, "gpu_") {
		t.Errorf("/metrics when off = %d\n%s", code, body)
	}
}

func TestIntervalSecondsRejectsNonPositive(t *testing.T) {
	if intervalSeconds("x", 0, 15) != 15*time.Second || intervalSeconds("x", -3, 60) != time.Minute || intervalSeconds("x", 5, 15) != 5*time.Second {
		t.Error("intervalSeconds")
	}
}

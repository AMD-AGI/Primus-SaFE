/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package main

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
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

func TestIntervalSecondsRejectsNonPositive(t *testing.T) {
	if intervalSeconds("x", 0, 15) != 15*time.Second || intervalSeconds("x", -3, 60) != time.Minute || intervalSeconds("x", 5, 15) != 5*time.Second {
		t.Error("intervalSeconds")
	}
}

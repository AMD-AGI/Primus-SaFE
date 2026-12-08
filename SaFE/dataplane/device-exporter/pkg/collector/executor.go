/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// CommandExecutor handles command execution with optional nsenter support.
type CommandExecutor struct {
	useNsenter    bool
	nsenterTarget int
}

// NewCommandExecutor creates a CommandExecutor configured from environment.
func NewCommandExecutor() *CommandExecutor {
	e := &CommandExecutor{nsenterTarget: 1}

	// Default to direct execution since the tools ship in the image.
	// Set DEVICE_EXPORTER_USE_NSENTER=true to use host tools via nsenter.
	switch strings.ToLower(os.Getenv("DEVICE_EXPORTER_USE_NSENTER")) {
	case "true", "1", "yes":
		e.useNsenter = true
	case "auto":
		e.useNsenter = e.detectContainerEnvironment()
	default:
		e.useNsenter = false
	}

	if target := os.Getenv("DEVICE_EXPORTER_NSENTER_TARGET"); target != "" {
		if t, err := strconv.Atoi(target); err == nil {
			e.nsenterTarget = t
		}
	}

	slog.Info("CommandExecutor initialized",
		"use_nsenter", e.useNsenter,
		"nsenter_target", e.nsenterTarget,
	)
	return e
}

func (e *CommandExecutor) detectContainerEnvironment() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		content := string(data)
		if strings.Contains(content, "docker") ||
			strings.Contains(content, "kubepods") ||
			strings.Contains(content, "containerd") {
			return true
		}
	}
	if _, err := os.Stat("/var/run/secrets/kubernetes.io"); err == nil {
		return true
	}
	return false
}

// Execute runs a command, optionally wrapped in nsenter.
func (e *CommandExecutor) Execute(cmdName string, args ...string) ([]byte, error) {
	var cmd *exec.Cmd
	if e.useNsenter {
		nsenterArgs := []string{
			"--target", strconv.Itoa(e.nsenterTarget),
			"--mount", "--uts", "--ipc", "--net", "--pid", "--",
			cmdName,
		}
		nsenterArgs = append(nsenterArgs, args...)
		cmd = exec.Command("nsenter", nsenterArgs...)
	} else {
		cmd = exec.Command(cmdName, args...)
	}

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("command failed: %w, stderr: %s", err, errBuf.String())
	}
	return outBuf.Bytes(), nil
}

// IsNsenterEnabled reports whether nsenter wrapping is active.
func (e *CommandExecutor) IsNsenterEnabled() bool { return e.useNsenter }

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

const (
	defaultSpurSpoolDir = "/var/spool/spur"

	spurJobScript = "spur_job.sh"
	spurNsScript  = "spur_ns.sh"

	// spurScriptMaxBytes caps a single script read to avoid pathological files.
	spurScriptMaxBytes = 1 << 20 // 1 MiB
)

// collectSpurJobs enumerates the spur spool directory (job<ID> subdirs) and
// reads each job's launch scripts. It reports on-disk facts only; consumers
// correlate job -> container and decide residual-container cleanup. This is the
// optional spur plugin, gated by Config.SpurPluginEnabled.
func collectSpurJobs(spoolDir, nodeName string) []model.SpurJob {
	if spoolDir == "" {
		spoolDir = defaultSpurSpoolDir
	}
	entries, err := os.ReadDir(spoolDir)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("spur plugin: failed to read spool dir", "dir", spoolDir, "error", err)
		}
		return nil
	}

	out := make([]model.SpurJob, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		jobID, ok := spurJobIDFromDir(e.Name())
		if !ok {
			continue
		}
		jobDir := filepath.Join(spoolDir, e.Name())

		sj := model.SpurJob{
			NodeName:  nodeName,
			JobID:     jobID,
			SpurJobSh: readSpurScript(filepath.Join(jobDir, spurJobScript)),
			SpurNsSh:  readSpurScript(filepath.Join(jobDir, spurNsScript)),
		}
		if info, err := os.Stat(jobDir); err == nil {
			sj.SpoolMtime = info.ModTime().Unix()
		}
		// Skip empty job dirs (neither script present) to avoid noise.
		if sj.SpurJobSh == "" && sj.SpurNsSh == "" {
			continue
		}
		out = append(out, sj)
	}

	slog.Debug("spur plugin: snapshot complete", "jobs", len(out), "dir", spoolDir)
	return out
}

// spurJobIDFromDir extracts the job id from a spool subdir named "job<ID>".
func spurJobIDFromDir(name string) (string, bool) {
	const prefix = "job"
	if !strings.HasPrefix(name, prefix) {
		return "", false
	}
	id := strings.TrimPrefix(name, prefix)
	if id == "" {
		return "", false
	}
	return id, true
}

// readSpurScript reads a spur script file, returning "" when it is absent or
// unreadable. Reads are capped at spurScriptMaxBytes.
func readSpurScript(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	buf := make([]byte, spurScriptMaxBytes)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return ""
	}
	return string(buf[:n])
}

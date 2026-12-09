/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSpurJobIDFromDir(t *testing.T) {
	cases := []struct {
		in     string
		wantID string
		wantOK bool
	}{
		{"job123", "123", true},
		{"job0", "0", true},
		{"job", "", false},
		{"notajob", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		id, ok := spurJobIDFromDir(c.in)
		if ok != c.wantOK || id != c.wantID {
			t.Errorf("spurJobIDFromDir(%q) = (%q,%v), want (%q,%v)", c.in, id, ok, c.wantID, c.wantOK)
		}
	}
}

// TestCollectSpurJobs builds a fake spool tree and verifies script contents are
// read, non-job and empty dirs are skipped, and job ids are extracted.
func TestCollectSpurJobs(t *testing.T) {
	spool := t.TempDir()

	// job42: both scripts present.
	job42 := filepath.Join(spool, "job42")
	mustMkdir(t, job42)
	mustWrite(t, filepath.Join(job42, spurJobScript), "#!/bin/bash\ndocker run --rm img\n")
	mustWrite(t, filepath.Join(job42, spurNsScript), "unshare\n")

	// job7: only spur_job.sh.
	job7 := filepath.Join(spool, "job7")
	mustMkdir(t, job7)
	mustWrite(t, filepath.Join(job7, spurJobScript), "echo hi\n")

	// jobEmpty: dir but no scripts -> skipped.
	mustMkdir(t, filepath.Join(spool, "job99"))
	// non-job dir -> skipped.
	mustMkdir(t, filepath.Join(spool, "misc"))

	jobs, err := collectSpurJobs(spool, "node-a")
	if err != nil {
		t.Fatal(err)
	}

	byID := map[string]bool{}
	for _, j := range jobs {
		byID[j.JobID] = true
		if j.NodeName != "node-a" {
			t.Errorf("job %s: node=%q want node-a", j.JobID, j.NodeName)
		}
		if j.SpoolMtime == 0 {
			t.Errorf("job %s: expected non-zero spool mtime", j.JobID)
		}
	}
	if len(jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d (%v)", len(jobs), byID)
	}
	if !byID["42"] || !byID["7"] {
		t.Errorf("expected jobs 42 and 7, got %v", byID)
	}
}

func TestCollectSpurJobsMissingDir(t *testing.T) {
	if jobs, err := collectSpurJobs(filepath.Join(t.TempDir(), "nope"), "n"); err != nil || jobs == nil || len(jobs) != 0 {
		t.Errorf("missing spool dir = %v, %v; want no jobs", jobs, err)
	}
}

func TestCollectSpurJobsUnreadableDir(t *testing.T) {
	// A file in place of the directory fails ReadDir, as EACCES or EIO would.
	notADir := filepath.Join(t.TempDir(), "spool")
	mustWrite(t, notADir, "x")
	if jobs, err := collectSpurJobs(notADir, "n"); err == nil || jobs != nil {
		t.Errorf("unreadable spool dir = %v, %v; want an error, not an empty node", jobs, err)
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

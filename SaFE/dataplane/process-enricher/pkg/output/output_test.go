/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package output

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// Past its size the file is renamed after the time and a new one started; the oldest backups beyond the bound go,
// and a backup of another file stays.
func TestRotates(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 23, 7, 0, 0, 0, time.UTC)
	f := &File{Path: filepath.Join(dir, "process-events.log"), MaxBytes: 10, MaxBackups: 2,
		Now: func() time.Time { now = now.Add(time.Second); return now }}
	defer f.Close()
	_ = os.WriteFile(filepath.Join(dir, "tetragon-2026-01-01T00-00-00.000.log"), nil, 0o644)
	for _, line := range []string{"aaaa\n", "bbbb\n", "cccc\n", "dddd\n", "eeee\n", "ffff\n", "gggg\n"} {
		if err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"process-events-2026-12-23T07-00-02.000.log", "process-events-2026-12-23T07-00-03.000.log",
		"process-events.log", "tetragon-2026-01-01T00-00-00.000.log"}
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Errorf("files %v", got)
	}
	if data, _ := os.ReadFile(f.Path); string(data) != "gggg\n" {
		t.Errorf("the file holds %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, want[1])); string(data) != "eeeeffff\n"[:0]+"eeee\nffff\n" {
		t.Errorf("the last backup holds %q", data)
	}
}

// A file that exists is appended to, counting what it holds.
func TestAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.log")
	_ = os.WriteFile(path, []byte("12345678\n"), 0o644)
	f := &File{Path: path, MaxBytes: 12}
	if err := f.Write([]byte("ab\n")); err != nil {
		t.Fatal(err)
	}
	if err := f.Write([]byte("cd\n")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if data, _ := os.ReadFile(path); string(data) != "cd\n" {
		t.Errorf("rotated at 12 bytes: %q", data)
	}
	if err := (&File{Path: filepath.Join(path, "x")}).Write([]byte("x")); err == nil {
		t.Error("a file that cannot be opened")
	}
	if err := (&File{}).Close(); err != nil {
		t.Error(err)
	}
}

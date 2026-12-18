/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package output

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// names lists the files of dir.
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

// The file and its backups are readable by their owner only, also a file that was there before with a wider mode;
// Perm sets another mode.
func TestFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps no Unix file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "process-events.log")
	_ = os.WriteFile(path, []byte("old\n"), 0o644)
	f := &File{Path: path, MaxBytes: 8}
	for _, line := range []string{"aaa\n", "bbb\n"} {
		if err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	for _, name := range names(t, dir) {
		if info, _ := os.Stat(filepath.Join(dir, name)); info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", name, info.Mode())
		}
	}
	if len(names(t, dir)) != 2 {
		t.Errorf("files %v", names(t, dir))
	}
	other := &File{Path: filepath.Join(dir, "other.log"), Perm: 0o640}
	_ = other.Write([]byte("x\n"))
	other.Close()
	if info, _ := os.Stat(other.Path); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", info.Mode())
	}
}

// shortFile writes half of what it is given and fails, as a full disk does; it fails to truncate when noTruncate is
// set.
type shortFile struct {
	*os.File
	noTruncate bool
}

// Write writes the first half of data and fails.
func (s *shortFile) Write(data []byte) (int, error) {
	n, _ := s.File.Write(data[:len(data)/2])
	return n, errors.New("no space left on device")
}

// Truncate truncates the file, or fails when noTruncate is set.
func (s *shortFile) Truncate(size int64) error {
	if s.noTruncate {
		return errors.New("read-only")
	}
	return s.File.Truncate(size)
}

// A write that stops partway leaves no fragment: it is truncated away, or, when it cannot be, the retry starts on a
// new line, so the lines around it stay whole.
func TestAPartialWriteLeavesWholeLines(t *testing.T) {
	for _, noTruncate := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "out.log")
		f := &File{Path: path}
		if err := f.Write([]byte(`{"a":1}` + "\n")); err != nil {
			t.Fatal(err)
		}
		file := f.file.(*os.File)
		f.file = &shortFile{File: file, noTruncate: noTruncate}
		if err := f.Write([]byte(`{"b":2}` + "\n")); err == nil {
			t.Fatal("the write fails")
		}
		f.file = file
		if err := f.Write([]byte(`{"b":2}` + "\n")); err != nil {
			t.Fatal(err)
		}
		f.Close()
		want := `{"a":1}` + "\n" + `{"b":2}` + "\n"
		// Windows does not truncate a file opened for appending.
		if noTruncate || runtime.GOOS == "windows" {
			want = `{"a":1}` + "\n" + `{"b"` + "\n" + `{"b":2}` + "\n"
		}
		if data, _ := os.ReadFile(path); string(data) != want {
			t.Errorf("truncate fails %v: %q", noTruncate, data)
		}
		if info, _ := os.Stat(path); info.Size() != f.size {
			t.Errorf("size %d, counted %d", info.Size(), f.size)
		}
	}
}

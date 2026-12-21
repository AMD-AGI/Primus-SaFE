/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package follow

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// appendTo appends data to path, creating it.
func appendTo(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

// texts is the text of lines.
func texts(lines []Line) []string {
	var out []string
	for _, l := range lines {
		out = append(out, string(l.Data))
	}
	return out
}

// readAll is the text of one Read of up to 1000 lines.
func readAll(t *testing.T, f *Follower) []string {
	t.Helper()
	lines, err := f.Read(1000)
	if err != nil {
		t.Fatal(err)
	}
	return texts(lines)
}

// Lines are read as they are completed, a line not ended yet when it ends, and the position after each is where the
// next one starts.
func TestReadsCompleteLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	f := &Follower{Path: path}
	if err := f.Open(nil, false); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := readAll(t, f); got != nil {
		t.Errorf("no file yet: %v", got)
	}
	appendTo(t, path, `{"a":1}`+"\n"+`{"b":`)
	lines, err := f.Read(10)
	if err != nil || !slices.Equal(texts(lines), []string{`{"a":1}`}) {
		t.Fatalf("%v %v", texts(lines), err)
	}
	if lines[0].Next.Offset != 8 || lines[0].Next.FingerprintLen != 13 {
		t.Errorf("position %+v", lines[0].Next)
	}
	appendTo(t, path, "2}\n")
	lines, _ = f.Read(10)
	if !slices.Equal(texts(lines), []string{`{"b":2}`}) || lines[0].Next.Offset != 16 {
		t.Errorf("%v %+v", texts(lines), lines)
	}
	if lines[0].Next.FingerprintLen != 16 {
		t.Errorf("the fingerprint grows with the file to its first KB: %+v", lines[0].Next)
	}
}

// A line longer than the limit is skipped, also when it comes in pieces, and the lines around it are read.
func TestSkipsLongLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	appendTo(t, path, "ok1\n"+strings.Repeat("x", 30))
	f := &Follower{Path: path, MaxLine: 20}
	if err := f.Open(nil, false); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := readAll(t, f); !slices.Equal(got, []string{"ok1"}) {
		t.Errorf("%v", got)
	}
	appendTo(t, path, strings.Repeat("y", 30)+"\nok2\n"+strings.Repeat("z", 25)+"\nok3\n")
	lines, _ := f.Read(10)
	if !slices.Equal(texts(lines), []string{"ok2", "ok3"}) || f.Skipped != 2 {
		t.Errorf("%v, skipped %d", texts(lines), f.Skipped)
	}
	if want := int64(4 + 61 + 4 + 26 + 4); lines[1].Next.Offset != want {
		t.Errorf("offset %d, want %d", lines[1].Next.Offset, want)
	}
}

// A reader that starts again goes on at its position; without one it starts at the end, or at the start.
func TestOpenAtAPosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	appendTo(t, path, "one\ntwo\n")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	lines, _ := f.Read(1)
	f.Close()
	appendTo(t, path, "three\n")

	again := &Follower{Path: path}
	pos := lines[0].Next
	pos.Offset = 4
	if err := again.Open(&pos, true); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, again); !slices.Equal(got, []string{"two", "three"}) {
		t.Errorf("from the position: %v", got)
	}
	again.Close()

	fresh := &Follower{Path: path}
	_ = fresh.Open(nil, true)
	appendTo(t, path, "four\n")
	if got := readAll(t, fresh); !slices.Equal(got, []string{"four"}) {
		t.Errorf("from the end: %v", got)
	}
	fresh.Close()

	unknown := &Follower{Path: path}
	if err := unknown.Open(&Position{Fingerprint: "nope", FingerprintLen: 3, Offset: 2}, true); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, unknown); len(got) != 4 {
		t.Errorf("a position in no file starts at the start: %v", got)
	}
	unknown.Close()
}

// A reader that starts again after the file was rotated reads the rest of the backup its position is in, then the
// later backups, then the file.
func TestOpenInABackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tetragon.log")
	appendTo(t, path, "a1\na2\na3\n")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	lines, _ := f.Read(1)
	pos := lines[0].Next
	pos.Offset = 3
	f.Close()

	if err := os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-00-00.000.log")); err != nil {
		t.Fatal(err)
	}
	appendTo(t, filepath.Join(dir, "tetragon-2026-12-23T07-10-00.000.log"), "b1\n")
	appendTo(t, filepath.Join(dir, "process-events.log"), "not mine\n")
	appendTo(t, path, "c1\n")

	again := &Follower{Path: path}
	if err := again.Open(&pos, true); err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	var got []string
	for range 5 {
		got = append(got, readAll(t, again)...)
	}
	if !slices.Equal(got, []string{"a2", "a3", "b1", "c1"}) {
		t.Errorf("read %v", got)
	}
	appendTo(t, path, "c2\n")
	if got := readAll(t, again); !slices.Equal(got, []string{"c2"}) {
		t.Errorf("then the file: %v", got)
	}
}

// A file replaced under the name by another one is left for it.
func TestFollowsAReplacedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	appendTo(t, path, "old1\n")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	defer f.Close()
	readAll(t, f)
	if err := os.WriteFile(path, []byte("new1\nnew2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var got []string
	for range 3 {
		got = append(got, readAll(t, f)...)
	}
	if !slices.Equal(got, []string{"new1", "new2"}) {
		t.Errorf("read %v", got)
	}
}

// A file rotated by renaming is read to its end, also what was written to it just before, and the new one after it.
func TestFollowsARotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file open for reading cannot be renamed on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tetragon.log")
	appendTo(t, path, "a1\n")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	defer f.Close()
	readAll(t, f)
	appendTo(t, path, "a2\n")
	if err := os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-00-00.000.log")); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, "b1\n")
	var got []string
	for range 3 {
		got = append(got, readAll(t, f)...)
	}
	if !slices.Equal(got, []string{"a2", "b1"}) {
		t.Errorf("read %v", got)
	}

	// The new file was empty when the reader came to it.
	if err := os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-10-00.000.log")); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, "")
	readAll(t, f)
	appendTo(t, path, "c1\n")
	if got := readAll(t, f); !slices.Equal(got, []string{"c1"}) {
		t.Errorf("read %v", got)
	}
}

// An empty file that another file replaces is left for it.
func TestLeavesAnEmptyFileReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file open for reading cannot be removed on Windows")
	}
	path := filepath.Join(t.TempDir(), "tetragon.log")
	appendTo(t, path, "")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	defer f.Close()
	readAll(t, f)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, "x\n")
	var got []string
	for range 2 {
		got = append(got, readAll(t, f)...)
	}
	if !slices.Equal(got, []string{"x"}) {
		t.Errorf("read %v", got)
	}
}

// A backlog is read in parts: max lines at most, and about maxReadBytes, each part going on where the last stopped.
func TestReadsABacklogInBoundedSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	line := strings.Repeat("a", 99)
	appendTo(t, path, strings.Repeat(line+"\n", 2500))
	f := &Follower{Path: path}
	if err := f.Open(nil, false); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i, want := range []int{1000, 1000, 500, 0} {
		lines, err := f.Read(1000)
		if err != nil || len(lines) != want {
			t.Fatalf("read %d: %d lines, %v", i, len(lines), err)
		}
		if want > 0 && lines[want-1].Next.Offset != int64(100*(1000*i+want)) {
			t.Errorf("read %d ends at %+v", i, lines[want-1].Next)
		}
	}

	big := filepath.Join(t.TempDir(), "tetragon.log")
	long := strings.Repeat("b", 200<<10)
	appendTo(t, big, strings.Repeat(long+"\n", 100))
	f2 := &Follower{Path: big}
	_ = f2.Open(nil, false)
	defer f2.Close()
	total, offset := 0, int64(0)
	for range 10 {
		lines, err := f2.Read(1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(lines)*len(long) > maxReadBytes+64<<10+len(long) {
			t.Errorf("one read holds %d lines of %d bytes", len(lines), len(long))
		}
		for _, l := range lines {
			if string(l.Data) != long {
				t.Fatalf("line %d is cut", total)
			}
			total++
			offset = l.Next.Offset
		}
	}
	if total != 100 || offset != int64(100*(len(long)+1)) {
		t.Errorf("read %d lines to %d", total, offset)
	}
}

// A read that fails is returned as an error, not taken for the end of the file.
func TestReturnsAFailedRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &Follower{Path: path}
	if err := f.Open(nil, false); err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if lines, err := f.Read(10); err == nil || len(lines) != 0 {
		t.Errorf("%d lines, %v", len(lines), err)
	}
}

// A rotation while the reader finishes the backups after a restart is not missed: the backups are listed again once
// the queued ones are read, and the one rotated meanwhile is read before the new file.
func TestReadsTheBackupsRotatedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tetragon.log")
	first := filepath.Join(dir, "tetragon-2026-12-23T07-00-00.000.log")
	appendTo(t, first, "a1\na2\na3\n")
	f := &Follower{Path: first}
	_ = f.Open(nil, false)
	lines, _ := f.Read(1)
	f.Close()
	appendTo(t, path, "b1\nb2\n")

	again := &Follower{Path: path}
	if err := again.Open(&lines[0].Next, true); err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	lines, _ = again.Read(1)
	got := texts(lines)
	if err := os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-10-00.000.log")); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, "c1\n")
	for range 6 {
		got = append(got, readAll(t, again)...)
	}
	if !slices.Equal(got, []string{"a2", "a3", "b1", "b2", "c1"}) {
		t.Errorf("read %v", got)
	}
}

// Two rotations between two reads: the backup in between is read too.
func TestFollowsTwoRotations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file open for reading cannot be renamed on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tetragon.log")
	appendTo(t, path, "a1\n")
	f := &Follower{Path: path}
	_ = f.Open(nil, false)
	defer f.Close()
	readAll(t, f)
	appendTo(t, path, "a2\n")
	_ = os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-00-00.000.log"))
	appendTo(t, path, "b1\n")
	_ = os.Rename(path, filepath.Join(dir, "tetragon-2026-12-23T07-10-00.000.log"))
	appendTo(t, path, "c1\n")
	var got []string
	for range 5 {
		got = append(got, readAll(t, f)...)
	}
	if !slices.Equal(got, []string{"a2", "b1", "c1"}) {
		t.Errorf("read %v", got)
	}
}

// A saved position is loaded back, readable by its owner only; one that does not parse or cannot be written fails.
func TestSavePosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "enricher.pos")
	if pos, err := LoadPosition(path); err != nil || pos != nil {
		t.Errorf("none saved: %v %v", pos, err)
	}
	want := Position{Fingerprint: "ab", FingerprintLen: 2, Offset: 99}
	if err := SavePosition(path, want); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadPosition(path); err != nil || *got != want {
		t.Errorf("%+v %v", got, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.WriteFile(path+".tmp", nil, 0o644)
		if err := SavePosition(path, want); err != nil {
			t.Fatal(err)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Errorf("the position file has mode %v", info.Mode())
		}
	}
	_ = os.WriteFile(path, []byte("{"), 0o644)
	if _, err := LoadPosition(path); err == nil {
		t.Error("a position that does not parse")
	}
	if err := SavePosition(filepath.Join(path, "x", "y"), want); err == nil {
		t.Error("a position that cannot be written")
	}
}

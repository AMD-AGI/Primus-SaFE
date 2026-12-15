/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package follow reads the lines a writer appends to a file that it rotates by renaming, as Tetragon's export file
// is rotated: the file is renamed to a backup in the same directory and a new one is created under the name. A
// Position says where the next line starts, and identifies the file by the bytes it starts with, so a reader that
// restarts goes on where it stopped, in a backup when the file was rotated meanwhile.
package follow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// fingerprintBytes is how much of a file's start identifies it.
const fingerprintBytes = 1024

// Position is where the next line of a file starts.
type Position struct {
	// Fingerprint is the hash of the file's first FingerprintLen bytes, which never change once written.
	Fingerprint    string `json:"fingerprint"`
	FingerprintLen int    `json:"fingerprint_len"`
	Offset         int64  `json:"offset"`
}

// Line is a line without its newline, and the position after it.
type Line struct {
	Data []byte
	Next Position
}

// Follower reads the complete lines of Path as they are written.
type Follower struct {
	// Path is the file the writer writes. Its backups are the other files of its directory that start with its name
	// without the extension and end with the extension (tetragon.log, tetragon-2026-12-23T07-20-00.000.log), and
	// sort by name in the order they were rotated.
	Path string
	// MaxLine bounds a line; a longer one is skipped and counted in Skipped.
	MaxLine int
	Skipped int

	file     *os.File
	pos      Position
	partial  []byte
	skipping bool
	// backup is set while reading a backup, which its writer no longer writes; queue are the backups to read after
	// it, oldest first, before Path.
	backup bool
	queue  []string
}

// Open starts reading at pos. Without a position it starts at Path's start, or at its end when fromEnd is set; with
// one that is in no file any more, at Path's start.
func (f *Follower) Open(pos *Position, fromEnd bool) error {
	if f.MaxLine <= 0 {
		f.MaxLine = 1 << 20
	}
	if pos != nil {
		if ok, err := f.openAt(f.Path, *pos); err != nil || ok {
			return err
		}
		backups, err := f.backups()
		if err != nil {
			return err
		}
		for i, b := range backups {
			ok, err := f.openAt(b, *pos)
			if err != nil {
				return err
			}
			if ok {
				f.backup, f.queue = true, backups[i+1:]
				return nil
			}
		}
		fromEnd = false
	}
	if err := f.reopen(); err != nil || f.file == nil || !fromEnd {
		return err
	}
	end, err := f.file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if f.pos, err = fingerprint(f.file); err != nil {
		return err
	}
	f.pos.Offset = end
	return nil
}

// openAt opens path at pos when it is the file pos is in.
func (f *Follower) openAt(path string, pos Position) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !matches(file, pos) {
		file.Close()
		return false, nil
	}
	if _, err := file.Seek(pos.Offset, io.SeekStart); err != nil {
		file.Close()
		return false, err
	}
	f.file, f.pos = file, pos
	return true, nil
}

func (f *Follower) backups() ([]string, error) {
	dir, base := filepath.Split(f.Path)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	entries, err := os.ReadDir(filepath.Clean(dir + "."))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && name != base && strings.HasPrefix(name, stem) && strings.HasSuffix(name, ext) {
			out = append(out, filepath.Join(dir, name))
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *Follower) reopen() error {
	file, err := os.Open(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	f.file, f.pos, f.partial, f.skipping = file, Position{}, nil, false
	return nil
}

// Read returns the complete lines written since the last call, about max of them at most. It moves on from a file
// the writer has left after reading it to its end.
func (f *Follower) Read(max int) ([]Line, error) {
	var lines []Line
	for len(lines) < max {
		if f.file == nil {
			if err := f.reopen(); err != nil || f.file == nil {
				return lines, err
			}
		}
		if f.pos.FingerprintLen > 0 && !matches(f.file, f.pos) {
			// The file was truncated, or rewritten in place: it is read again from its start.
			if _, err := f.file.Seek(0, io.SeekStart); err != nil {
				return lines, err
			}
			f.pos, f.partial, f.skipping = Position{}, nil, false
		}
		got, err := f.readLines()
		lines = append(lines, got...)
		if err != nil || len(got) > 0 {
			return lines, err
		}
		left, err := f.left()
		if err != nil || !left {
			return lines, err
		}
		// What was written to the old file before the rename is read before it is left.
		if got, err = f.readLines(); err != nil || len(got) > 0 {
			return append(lines, got...), err
		}
		f.next()
	}
	return lines, nil
}

// left reports whether the writer has left the current file: a backup once read to its end, the file under Path
// once Path names another one.
func (f *Follower) left() (bool, error) {
	if f.backup {
		return true, nil
	}
	current, err := os.Open(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer current.Close()
	if f.pos.FingerprintLen > 0 {
		return !matches(current, f.pos), nil
	}
	// Nothing was read from the current file yet: Path names another file if it is not this one.
	info, err := current.Stat()
	if err != nil {
		return false, err
	}
	mine, err := f.file.Stat()
	if err != nil {
		return false, err
	}
	return !os.SameFile(info, mine), nil
}

// next leaves the current file for the next backup to read, or for Path.
func (f *Follower) next() {
	f.file.Close()
	f.file, f.partial, f.skipping = nil, nil, false
	for len(f.queue) > 0 {
		path := f.queue[0]
		f.queue = f.queue[1:]
		if file, err := os.Open(path); err == nil {
			f.file, f.pos = file, Position{}
			return
		}
	}
	f.backup = false
}

// readLines reads the complete lines written to the current file since the last read.
func (f *Follower) readLines() ([]Line, error) {
	var lines []Line
	buf := make([]byte, 64<<10)
	read := false
	for {
		n, err := f.file.Read(buf)
		if n > 0 {
			read = true
			lines = append(lines, f.split(buf[:n])...)
		}
		if errors.Is(err, io.EOF) || n == 0 {
			break
		}
		if err != nil {
			return lines, err
		}
	}
	if read && f.pos.FingerprintLen < fingerprintBytes {
		fp, err := fingerprint(f.file)
		if err != nil {
			return lines, err
		}
		f.pos.Fingerprint, f.pos.FingerprintLen = fp.Fingerprint, fp.FingerprintLen
		for i := range lines {
			lines[i].Next.Fingerprint, lines[i].Next.FingerprintLen = fp.Fingerprint, fp.FingerprintLen
		}
	}
	return lines, nil
}

// split cuts what was read into lines, keeping a line not yet ended for the next read.
func (f *Follower) split(data []byte) []Line {
	var lines []Line
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		chunk := data
		if end >= 0 {
			chunk = data[:end]
		}
		if !f.skipping && len(f.partial)+len(chunk) > f.MaxLine {
			f.skipping = true
			f.pos.Offset += int64(len(f.partial))
			f.partial = nil
			f.Skipped++
		}
		if f.skipping {
			f.pos.Offset += int64(len(chunk))
		} else {
			f.partial = append(f.partial, chunk...)
		}
		if end < 0 {
			return lines
		}
		data = data[end+1:]
		if f.skipping {
			f.pos.Offset++
			f.skipping = false
			continue
		}
		f.pos.Offset += int64(len(f.partial)) + 1
		lines = append(lines, Line{Data: f.partial, Next: f.pos})
		f.partial = nil
	}
	return lines
}

func fingerprint(file *os.File) (Position, error) {
	buf := make([]byte, fingerprintBytes)
	n, err := file.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return Position{}, err
	}
	if n == 0 {
		return Position{}, nil
	}
	sum := sha256.Sum256(buf[:n])
	return Position{Fingerprint: hex.EncodeToString(sum[:]), FingerprintLen: n}, nil
}

// matches reports whether file is the one pos is in: it starts with the bytes pos was taken from and is at least as
// long as pos's offset.
func matches(file *os.File, pos Position) bool {
	if pos.FingerprintLen <= 0 || pos.FingerprintLen > fingerprintBytes {
		return false
	}
	info, err := file.Stat()
	if err != nil || info.Size() < pos.Offset {
		return false
	}
	buf := make([]byte, pos.FingerprintLen)
	if n, _ := file.ReadAt(buf, 0); n != len(buf) {
		return false
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]) == pos.Fingerprint
}

// Close closes the current file.
func (f *Follower) Close() error {
	if f.file == nil {
		return nil
	}
	return f.file.Close()
}

// LoadPosition reads a position SavePosition wrote; nil when there is none.
func LoadPosition(path string) (*Position, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pos := &Position{}
	if err := json.Unmarshal(raw, pos); err != nil {
		return nil, fmt.Errorf("read the position in %s: %w", path, err)
	}
	return pos, nil
}

// SavePosition writes pos to path through a temporary file, so a crash leaves the old position or the new one.
func SavePosition(path string, pos Position) error {
	raw, _ := json.Marshal(pos)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

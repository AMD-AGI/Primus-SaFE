/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package output writes the enriched records to a file that it rotates as Tetragon rotates its export file: past
// MaxBytes the file is renamed to <name>-<UTC time>.<ext> in its directory, and the oldest backups beyond
// MaxBackups are removed. A reader that follows the file by its inode, as fluent-bit does, reads on in the renamed
// one to its end.
package output

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultPerm is the mode of the file when File.Perm is not set, the one Tetragon gives its export file: the records
// hold the arguments of every process, which the redaction does not clear of every credential.
const DefaultPerm os.FileMode = 0o600

// File is the output file.
type File struct {
	Path       string
	MaxBytes   int64
	MaxBackups int
	// Perm is the mode of the file, and so of its backups; DefaultPerm when zero.
	Perm os.FileMode
	// Now names the backups; time.Now when nil.
	Now func() time.Time

	file handle
	size int64
	// cut is set when a write stopped partway and its fragment could not be taken back: the next line is started on
	// a line of its own.
	cut bool
}

// handle is the open file, as Write uses it.
type handle interface {
	io.Writer
	Truncate(size int64) error
	Close() error
}

// Write appends data, rotating the file first when data would take it past MaxBytes. What a write that stops partway
// wrote is truncated away, so the file holds whole lines and the retry appends to the last of them.
func (f *File) Write(data []byte) error {
	if f.file == nil {
		if err := f.open(); err != nil {
			return err
		}
	}
	if f.MaxBytes > 0 && f.size > 0 && f.size+int64(len(data)) > f.MaxBytes {
		if err := f.rotate(); err != nil {
			return err
		}
	}
	if f.cut {
		data = append([]byte{'\n'}, data...)
	}
	n, err := f.file.Write(data)
	if err == nil {
		f.size += int64(n)
		f.cut = false
		return nil
	}
	if n > 0 {
		if terr := f.file.Truncate(f.size); terr != nil {
			f.size += int64(n)
			f.cut = true
		}
	}
	return err
}

// open opens the file for appending, creating it, and sets its mode, which a file that exists would keep.
func (f *File) open() error {
	perm := f.Perm
	if perm == 0 {
		perm = DefaultPerm
	}
	file, err := os.OpenFile(f.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
	if err != nil {
		return err
	}
	if err := file.Chmod(perm); err != nil {
		file.Close()
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	f.file, f.size, f.cut = file, info.Size(), false
	return nil
}

// rotate renames the file to a backup named after the time, removes the backups beyond MaxBackups and starts a new
// file.
func (f *File) rotate() error {
	if err := f.file.Close(); err != nil {
		return err
	}
	f.file = nil
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	ext := filepath.Ext(f.Path)
	stem := strings.TrimSuffix(f.Path, ext)
	backup := stem + "-" + now().UTC().Format("2006-01-02T15-04-05.000") + ext
	if err := os.Rename(f.Path, backup); err != nil {
		return err
	}
	f.prune()
	return f.open()
}

// prune removes the oldest backups beyond MaxBackups; their names sort by the time in them.
func (f *File) prune() {
	if f.MaxBackups <= 0 {
		return
	}
	dir, base := filepath.Split(f.Path)
	ext := filepath.Ext(base)
	prefix := strings.TrimSuffix(base, ext) + "-"
	entries, err := os.ReadDir(filepath.Clean(dir + "."))
	if err != nil {
		return
	}
	var backups []string
	for _, e := range entries {
		if name := e.Name(); !e.IsDir() && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ext) {
			backups = append(backups, name)
		}
	}
	sort.Strings(backups)
	for len(backups) > f.MaxBackups {
		_ = os.Remove(filepath.Join(dir, backups[0]))
		backups = backups[1:]
	}
}

// Close closes the file.
func (f *File) Close() error {
	if f.file == nil {
		return nil
	}
	return f.file.Close()
}

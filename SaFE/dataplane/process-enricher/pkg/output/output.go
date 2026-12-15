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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// File is the output file.
type File struct {
	Path       string
	MaxBytes   int64
	MaxBackups int
	// Now names the backups; time.Now when nil.
	Now func() time.Time

	file *os.File
	size int64
}

// Write appends data, rotating the file first when data would take it past MaxBytes.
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
	n, err := f.file.Write(data)
	f.size += int64(n)
	return err
}

func (f *File) open() error {
	file, err := os.OpenFile(f.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	f.file, f.size = file, info.Size()
	return nil
}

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

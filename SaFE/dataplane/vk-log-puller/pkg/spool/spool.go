/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package spool is a bounded on-disk FIFO of batches that could not be sent
// yet. Each batch is one NDJSON payload kept in its own file, named by a
// monotonically increasing sequence so that a restart reloads them in order.
//
// When the total size would pass the cap, the oldest batches are deleted and
// reported through the onDrop callback.
package spool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	fileSuffix = ".batch"
	tmpPrefix  = ".tmp-"
	// maxReadFailures is how often the oldest batch may fail to be read before it is dropped, so that one
	// unreadable file does not hold back every batch behind it.
	maxReadFailures = 3
)

type entry struct {
	id   string
	size int64
}

// Spool is safe for concurrent use.
type Spool struct {
	dir    string
	max    int64
	onDrop func(batches int, bytes int64)

	mu      sync.Mutex
	items   []entry // oldest first
	bytes   int64
	nextSeq uint64
	// inflight is the batch Peek handed out and Ack has not removed yet; eviction leaves it alone, so a batch is
	// never counted as dropped and then as shipped.
	inflight string
	// readFailures counts the failed reads of the oldest batch.
	readFailures int
}

// Open creates dir if needed and reloads the batches a previous run left in
// it. Leftover temporary files are removed. If the reloaded batches exceed
// maxBytes the oldest are dropped and reported through onDrop, which may be
// nil.
func Open(dir string, maxBytes int64, onDrop func(batches int, bytes int64)) (*Spool, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("spool: maxBytes must be positive, got %d", maxBytes)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("spool: create dir: %w", err)
	}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("spool: read dir: %w", err)
	}
	s := &Spool{dir: dir, max: maxBytes, onDrop: onDrop, nextSeq: 1}
	type loaded struct {
		seq uint64
		entry
	}
	var found []loaded
	for _, de := range names {
		name := de.Name()
		if strings.HasPrefix(name, tmpPrefix) {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		seq, ok := parseSeq(name)
		if !ok || de.IsDir() {
			continue
		}
		info, err := de.Info()
		if err != nil {
			return nil, fmt.Errorf("spool: stat %s: %w", name, err)
		}
		found = append(found, loaded{seq, entry{id: name, size: info.Size()}})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].seq < found[j].seq })
	for _, f := range found {
		s.items = append(s.items, f.entry)
		s.bytes += f.size
		s.nextSeq = f.seq + 1
	}
	batches, dropped, err := s.evict(0)
	if batches > 0 && onDrop != nil {
		onDrop(batches, dropped)
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Put stores one batch. A batch larger than the cap is dropped and reported
// like any other drop.
func (s *Spool) Put(data []byte) error {
	size := int64(len(data))
	if size > s.max {
		s.report(1, size)
		return nil
	}
	s.mu.Lock()
	batches, dropped, err := s.evict(size)
	if err == nil {
		err = s.write(data)
	}
	s.mu.Unlock()
	s.report(batches, dropped)
	return err
}

// Peek returns the oldest batch without removing it. ok is false when the
// spool is empty. A batch that fails to be read maxReadFailures times in a row
// is dropped and reported, and the next one is returned.
func (s *Spool) Peek() (id string, data []byte, ok bool, err error) {
	var dropped int
	var droppedBytes int64
	defer func() { s.report(dropped, droppedBytes) }()
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.items) > 0 {
		e := s.items[0]
		data, err := os.ReadFile(filepath.Join(s.dir, e.id))
		if errors.Is(err, os.ErrNotExist) {
			// Removed behind our back: forget it and try the next one.
			s.items = s.items[1:]
			s.bytes -= e.size
			s.readFailures = 0
			continue
		}
		if err != nil {
			if s.readFailures++; s.readFailures < maxReadFailures {
				return "", nil, false, fmt.Errorf("spool: read %s: %w", e.id, err)
			}
			_ = os.Remove(filepath.Join(s.dir, e.id))
			s.items = s.items[1:]
			s.bytes -= e.size
			s.readFailures = 0
			dropped++
			droppedBytes += e.size
			continue
		}
		s.readFailures = 0
		s.inflight = e.id
		return e.id, data, true, nil
	}
	return "", nil, false, nil
}

// Ack removes the batch with the given id, as returned by Peek. An unknown id
// is not an error: the batch is already gone.
func (s *Spool) Ack(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.items {
		if e.id != id {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("spool: remove %s: %w", id, err)
		}
		s.items = append(s.items[:i], s.items[i+1:]...)
		s.bytes -= e.size
		if s.inflight == id {
			s.inflight = ""
		}
		return nil
	}
	return nil
}

// Bytes is the total size of the batches on disk.
func (s *Spool) Bytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// evict deletes the oldest batches until extra more bytes fit under the cap,
// leaving the batch in flight, which may keep the spool over the cap by that
// batch until it is acked. The caller holds s.mu, or owns s alone. It returns
// what it deleted, also on error.
func (s *Spool) evict(extra int64) (batches int, bytes int64, err error) {
	for s.bytes+extra > s.max {
		i := 0
		if i < len(s.items) && s.items[i].id == s.inflight {
			i++
		}
		if i >= len(s.items) {
			break
		}
		e := s.items[i]
		if err := os.Remove(filepath.Join(s.dir, e.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return batches, bytes, fmt.Errorf("spool: drop %s: %w", e.id, err)
		}
		s.items = append(s.items[:i], s.items[i+1:]...)
		s.bytes -= e.size
		batches++
		bytes += e.size
	}
	return batches, bytes, nil
}

// write stores data under the next sequence, atomically. The caller holds s.mu.
func (s *Spool) write(data []byte) error {
	id := fmt.Sprintf("%020d%s", s.nextSeq, fileSuffix)
	tmp := filepath.Join(s.dir, tmpPrefix+id)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("spool: write %s: %w", id, err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, id)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("spool: rename %s: %w", id, err)
	}
	s.nextSeq++
	s.items = append(s.items, entry{id: id, size: int64(len(data))})
	s.bytes += int64(len(data))
	return nil
}

// report calls onDrop outside the lock, so the callback may use the spool.
func (s *Spool) report(batches int, bytes int64) {
	if batches > 0 && s.onDrop != nil {
		s.onDrop(batches, bytes)
	}
}

func parseSeq(name string) (uint64, bool) {
	num, ok := strings.CutSuffix(name, fileSuffix)
	if !ok {
		return 0, false
	}
	seq, err := strconv.ParseUint(num, 10, 64)
	return seq, err == nil
}

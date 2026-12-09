/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package checkpoint keeps the resume point of each followed container: the
// timestamp of the last log line shipped, used as sinceTime after a restart.
//
// The store lives in memory and is written to one JSON file by Flush. A file
// that cannot be parsed is moved aside and the store starts empty.
package checkpoint

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	fileName = "checkpoints.json"
	tmpName  = fileName + ".tmp"
)

// Key names one run of a container: a restarted container has a new key.
func Key(podUID, container string, restart int) string {
	return podUID + "/" + container + "/" + strconv.Itoa(restart)
}

// Store is safe for concurrent use.
type Store struct {
	path string

	mu sync.Mutex
	m  map[string]time.Time
}

// Open creates dir if needed and loads the checkpoint file in it. A corrupt
// file is renamed to checkpoints.json.corrupt-<unix nanoseconds>, a warning is
// logged, and the store starts empty. Only a failure to prepare dir is
// returned.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("checkpoint: create dir: %w", err)
	}
	s := &Store{path: filepath.Join(dir, fileName), m: map[string]time.Time{}}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &s.m)
	}
	if err != nil {
		aside := s.path + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		if rerr := os.Rename(s.path, aside); rerr != nil {
			log.Printf("checkpoint: %s unreadable (%v), could not move it aside: %v; starting empty", s.path, err, rerr)
		} else {
			log.Printf("checkpoint: %s unreadable (%v), moved to %s; starting empty", s.path, err, aside)
		}
		s.m = map[string]time.Time{}
	}
	return s, nil
}

// Get returns the checkpoint of key.
func (s *Store) Get(key string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts, ok := s.m[key]
	return ts, ok
}

// Set records ts for key. It only moves forward: an older or equal ts is
// ignored.
func (s *Store) Set(key string, ts time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.m[key]; ok && !ts.After(old) {
		return
	}
	s.m[key] = ts
}

// Delete forgets key.
func (s *Store) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; ok {
		delete(s.m, key)
	}
}

// Prune deletes the keys of the Pods keep refuses, and returns how many it deleted.
func (s *Store) Prune(keep func(podUID string) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key := range s.m {
		podUID, _, _ := strings.Cut(key, "/")
		if !keep(podUID) {
			delete(s.m, key)
			n++
		}
	}
	return n
}

// Flush writes the store to its file atomically (tmp + rename).
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(s.m)
	if err != nil {
		return fmt.Errorf("checkpoint: encode: %w", err)
	}
	tmp := filepath.Join(filepath.Dir(s.path), tmpName)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("checkpoint: write: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("checkpoint: rename: %w", err)
	}
	return nil
}

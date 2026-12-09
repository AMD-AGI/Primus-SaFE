/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustOpen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func TestKey(t *testing.T) {
	if got, want := Key("uid-1", "main", 2), "uid-1/main/2"; got != want {
		t.Fatalf("Key = %q, want %q", got, want)
	}
	if Key("u", "c", 0) == Key("u", "c", 1) {
		t.Fatal("restart count must change the key")
	}
}

func TestSetOnlyMovesForward(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	if _, ok := s.Get("k"); ok {
		t.Fatal("Get on an empty store returned ok")
	}
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	s.Set("k", t1)
	s.Set("k", t1.Add(-time.Second))
	s.Set("k", t1)
	if got, _ := s.Get("k"); !got.Equal(t1) {
		t.Fatalf("Get = %v, want %v", got, t1)
	}
	t2 := t1.Add(time.Nanosecond)
	s.Set("k", t2)
	if got, _ := s.Get("k"); !got.Equal(t2) {
		t.Fatalf("Get = %v, want %v", got, t2)
	}
}

func TestFlushAndReload(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	t2 := t1.Add(time.Hour)
	s.Set("a", t1)
	s.Set("b", t2)
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, tmpName)); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}

	s = mustOpen(t, dir)
	for k, want := range map[string]time.Time{"a": t1, "b": t2} {
		if got, ok := s.Get(k); !ok || !got.Equal(want) {
			t.Fatalf("Get(%s) = %v, %v, want %v", k, got, ok, want)
		}
	}
}

func TestDelete(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	s.Set("a", time.Unix(10, 0))
	s.Set("b", time.Unix(20, 0))
	s.Delete("a")
	s.Delete("missing")
	if _, ok := s.Get("a"); ok {
		t.Fatal("deleted key still present")
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	s = mustOpen(t, dir)
	if _, ok := s.Get("a"); ok {
		t.Fatal("deleted key came back after reload")
	}
	if _, ok := s.Get("b"); !ok {
		t.Fatal("kept key lost after reload")
	}
	// A deleted key may be set again to an older time.
	s.Delete("b")
	s.Set("b", time.Unix(5, 0))
	if got, _ := s.Get("b"); !got.Equal(time.Unix(5, 0)) {
		t.Fatalf("Get = %v", got)
	}
}

func TestCorruptFileMovedAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	if err := os.WriteFile(path, []byte(`{"a": not json`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir)
	if _, ok := s.Get("a"); ok {
		t.Fatal("corrupt file must give an empty store")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt file still in place: %v", err)
	}
	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("moved-aside files = %v", aside)
	}
	if data, _ := os.ReadFile(aside[0]); !strings.Contains(string(data), "not json") {
		t.Fatalf("moved-aside content = %q", data)
	}

	// The store works afterwards.
	s.Set("a", time.Unix(1, 0))
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, ok := mustOpen(t, dir).Get("a"); !ok {
		t.Fatal("flush after recovery not reloaded")
	}
}

func TestConcurrentUse(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				s.Set("k", time.Unix(int64(j), 0))
				s.Get("k")
				if err := s.Flush(); err != nil {
					t.Errorf("Flush: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	if got, _ := s.Get("k"); !got.Equal(time.Unix(99, 0)) {
		t.Fatalf("Get = %v", got)
	}
}

func TestPruneKeepsOnlyTheWantedPods(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(100, 0)
	s.Set(Key("live", "main", 0), ts)
	s.Set(Key("gone", "main", 0), ts)
	s.Set(Key("gone", "side", 2), ts)
	if n := s.Prune(func(uid string) bool { return uid == "live" }); n != 2 {
		t.Errorf("pruned %d, want 2", n)
	}
	if _, ok := s.Get(Key("live", "main", 0)); !ok {
		t.Error("the live Pod's key was pruned")
	}
	if _, ok := s.Get(Key("gone", "side", 2)); ok {
		t.Error("a gone Pod's key was kept")
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package spool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type drops struct {
	mu      sync.Mutex
	calls   int
	batches int
	bytes   int64
}

func (d *drops) record(batches int, bytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.batches += batches
	d.bytes += bytes
}

func mustOpen(t *testing.T, dir string, max int64, d *drops) *Spool {
	t.Helper()
	var f func(int, int64)
	if d != nil {
		f = d.record
	}
	s, err := Open(dir, max, f)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func mustPut(t *testing.T, s *Spool, data string) {
	t.Helper()
	if err := s.Put([]byte(data)); err != nil {
		t.Fatalf("Put(%q): %v", data, err)
	}
}

func mustPop(t *testing.T, s *Spool) string {
	t.Helper()
	id, data, ok, err := s.Peek()
	if err != nil || !ok {
		t.Fatalf("Peek: ok=%v err=%v", ok, err)
	}
	if err := s.Ack(id); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	return string(data)
}

func TestFIFOOrderAndAck(t *testing.T) {
	s := mustOpen(t, t.TempDir(), 1<<20, nil)
	if _, _, ok, err := s.Peek(); ok || err != nil {
		t.Fatalf("empty Peek: ok=%v err=%v", ok, err)
	}
	for i := 0; i < 12; i++ {
		mustPut(t, s, fmt.Sprintf("batch-%d", i))
	}
	id1, d1, _, _ := s.Peek()
	id2, d2, _, _ := s.Peek()
	if id1 != id2 || string(d1) != "batch-0" || string(d2) != "batch-0" {
		t.Fatalf("Peek must not remove: %s %q / %s %q", id1, d1, id2, d2)
	}
	for i := 0; i < 12; i++ {
		if got, want := mustPop(t, s), fmt.Sprintf("batch-%d", i); got != want {
			t.Fatalf("pop %d = %q, want %q", i, got, want)
		}
	}
	if s.Bytes() != 0 {
		t.Fatalf("Bytes = %d, want 0", s.Bytes())
	}
	if err := s.Ack(id1); err != nil {
		t.Fatalf("Ack of a removed id: %v", err)
	}
}

func TestReloadAfterReopen(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, 1<<20, nil)
	for _, b := range []string{"aa", "bbb", "cccc"} {
		mustPut(t, s, b)
	}
	mustPop(t, s)
	// A leftover temporary file and a stray file must be ignored.
	if err := os.WriteFile(filepath.Join(dir, tmpPrefix+"x"+fileSuffix), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	s = mustOpen(t, dir, 1<<20, nil)
	if got := s.Bytes(); got != 7 {
		t.Fatalf("Bytes after reopen = %d, want 7", got)
	}
	mustPut(t, s, "d")
	for _, want := range []string{"bbb", "cccc", "d"} {
		if got := mustPop(t, s); got != want {
			t.Fatalf("pop = %q, want %q", got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, tmpPrefix+"x"+fileSuffix)); !os.IsNotExist(err) {
		t.Fatalf("temporary file not removed: %v", err)
	}
}

func TestSequenceOrderAcrossDigits(t *testing.T) {
	dir := t.TempDir()
	// Names that sort wrongly as text but right as numbers.
	for _, n := range []string{"9", "10", "100"} {
		if err := os.WriteFile(filepath.Join(dir, n+fileSuffix), []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := mustOpen(t, dir, 1<<20, nil)
	mustPut(t, s, "new")
	for _, want := range []string{"9", "10", "100", "new"} {
		if got := mustPop(t, s); got != want {
			t.Fatalf("pop = %q, want %q", got, want)
		}
	}
}

func TestCapDropsOldestFirst(t *testing.T) {
	d := &drops{}
	s := mustOpen(t, t.TempDir(), 10, d)
	mustPut(t, s, "aaaa") // 4
	mustPut(t, s, "bbbb") // 8
	if d.calls != 0 {
		t.Fatalf("unexpected drop: %+v", d)
	}
	mustPut(t, s, "cccc") // 12 > 10: drop "aaaa"
	if d.calls != 1 || d.batches != 1 || d.bytes != 4 {
		t.Fatalf("drops after 3rd put = %+v", d)
	}
	mustPut(t, s, "dddddddd") // 8: needs 16 free of 10, drops bbbb and cccc
	if d.calls != 2 || d.batches != 3 || d.bytes != 12 {
		t.Fatalf("drops after 4th put = %+v", d)
	}
	if got := s.Bytes(); got != 8 {
		t.Fatalf("Bytes = %d, want 8", got)
	}
	if got := mustPop(t, s); got != "dddddddd" {
		t.Fatalf("pop = %q", got)
	}
}

func TestOversizeBatchDropped(t *testing.T) {
	d := &drops{}
	s := mustOpen(t, t.TempDir(), 5, d)
	mustPut(t, s, "abc")
	mustPut(t, s, "123456")
	if d.calls != 1 || d.batches != 1 || d.bytes != 6 {
		t.Fatalf("drops = %+v", d)
	}
	// The oversize batch must not evict what already fits.
	if got := s.Bytes(); got != 3 {
		t.Fatalf("Bytes = %d, want 3", got)
	}
	if got := mustPop(t, s); got != "abc" {
		t.Fatalf("pop = %q", got)
	}
}

func TestReopenWithSmallerCapDrops(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, 100, nil)
	mustPut(t, s, "aaaa")
	mustPut(t, s, "bbbb")
	d := &drops{}
	s = mustOpen(t, dir, 5, d)
	if d.batches != 1 || d.bytes != 4 {
		t.Fatalf("drops = %+v", d)
	}
	if got := mustPop(t, s); got != "bbbb" {
		t.Fatalf("pop = %q", got)
	}
}

func TestOpenRejectsBadCap(t *testing.T) {
	if _, err := Open(t.TempDir(), 0, nil); err == nil {
		t.Fatal("Open with maxBytes 0 succeeded")
	}
}

func TestConcurrentPutPeekAck(t *testing.T) {
	d := &drops{}
	s := mustOpen(t, t.TempDir(), 1<<20, d)
	const writers, per = 4, 50
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				if err := s.Put([]byte(fmt.Sprintf("w%d-%d", w, i))); err != nil {
					t.Errorf("Put: %v", err)
					return
				}
			}
		}(w)
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	var readers sync.WaitGroup
	done := make(chan struct{})
	for r := 0; r < 3; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				id, data, ok, err := s.Peek()
				if err != nil {
					t.Errorf("Peek: %v", err)
					return
				}
				if !ok {
					select {
					case <-done:
						return
					default:
						continue
					}
				}
				if err := s.Ack(id); err != nil {
					t.Errorf("Ack: %v", err)
					return
				}
				// Two readers may peek the same batch; count it once.
				mu.Lock()
				seen[string(data)] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(done)
	readers.Wait()
	if len(seen) != writers*per {
		t.Fatalf("saw %d distinct batches, want %d", len(seen), writers*per)
	}
	if d.calls != 0 || s.Bytes() != 0 {
		t.Fatalf("drops=%+v bytes=%d", d, s.Bytes())
	}
	for w := 0; w < writers; w++ {
		if !seen[fmt.Sprintf("w%d-%d", w, per-1)] {
			t.Fatalf("missing last batch of writer %d", w)
		}
	}
}

func TestPutLargePayloadRoundTrip(t *testing.T) {
	s := mustOpen(t, t.TempDir(), 1<<20, nil)
	payload := strings.Repeat(`{"message":"x"}`+"\n", 1000)
	mustPut(t, s, payload)
	if got := mustPop(t, s); got != payload {
		t.Fatalf("payload changed, len %d vs %d", len(got), len(payload))
	}
}

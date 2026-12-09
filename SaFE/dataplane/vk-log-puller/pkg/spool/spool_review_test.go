/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package spool

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPeekDropsABatchItCannotRead(t *testing.T) {
	dir := t.TempDir()
	d := &drops{}
	s := mustOpen(t, dir, 1<<20, d)
	mustPut(t, s, "broken")
	mustPut(t, s, "next")
	id, _, _, _ := s.Peek()
	// A directory in place of the file fails every read, as EIO or a lost permission would.
	path := filepath.Join(dir, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < maxReadFailures; i++ {
		if _, _, ok, err := s.Peek(); err == nil || ok {
			t.Fatalf("read failure %d: ok=%v err=%v, want the error", i, ok, err)
		}
	}
	if got := mustPop(t, s); got != "next" {
		t.Fatalf("after %d failures Peek gave %q, want the next batch", maxReadFailures, got)
	}
	if d.batches != 1 || d.bytes != int64(len("broken")) {
		t.Errorf("drops = %d batches, %d bytes; want the unreadable batch", d.batches, d.bytes)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the unreadable batch is still on disk: %v", err)
	}
}

func TestEvictionLeavesTheBatchInFlight(t *testing.T) {
	d := &drops{}
	s := mustOpen(t, t.TempDir(), 10, d)
	mustPut(t, s, "aaaa")
	mustPut(t, s, "bbbb")
	id, data, _, _ := s.Peek()
	if string(data) != "aaaa" {
		t.Fatalf("Peek = %q", data)
	}
	mustPut(t, s, "cccc")
	if d.batches != 1 {
		t.Fatalf("drops = %d, want one batch to make room", d.batches)
	}
	if err := s.Ack(id); err != nil {
		t.Fatal(err)
	}
	if got := mustPop(t, s); got != "cccc" {
		t.Errorf("next = %q: the batch in flight must have stayed and bbbb gone", got)
	}
}

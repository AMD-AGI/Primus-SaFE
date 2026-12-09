/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAnInventoryWithoutTheGPUsOfAGPUNodeIsIncomplete(t *testing.T) {
	byPath := fakeNode(t)
	ctx := context.Background()
	good := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)
	if !good.complete() {
		t.Fatalf("a full inventory is incomplete: %v", good.missing)
	}

	withTool(t, "amd-smi", "exit 1\n")
	first := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)
	first.keepFailedFrom(nil)
	if first.complete() {
		t.Error("a GPU node whose amd-smi failed, with nothing to keep, has a complete inventory")
	}
	later := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)
	later.keepFailedFrom(good)
	if !later.complete() {
		t.Errorf("an inventory that kept the previous GPUs is incomplete: %v", later.missing)
	}

	cpuOnly := collectInventory(ctx, NewCommandExecutor(), "node-a", t.TempDir())
	cpuOnly.keepFailedFrom(nil)
	if cpuOnly.missing[deviceTypeGPU] {
		t.Error("a node without /dev/dri entries is missing GPUs")
	}
}

func TestStartPublishesNothingFromAnIncompleteFirstInventory(t *testing.T) {
	byPath := fakeNode(t)
	withTool(t, "amd-smi", "exit 1\n")
	s := &recordingSink{}
	c := New(Config{
		InventoryInterval: 20 * time.Millisecond, BindingInterval: 20 * time.Millisecond, MountInterval: time.Hour,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveCRI(t),
	}, s)
	start := time.Now()
	runUntil(t, c, func() bool { return time.Since(start) > 300*time.Millisecond })
	if d, b, _, _, _ := s.counts(); d != 0 || b != 0 {
		t.Errorf("published %d inventories and %d binding snapshots without the node's GPUs", d, b)
	}
}

func TestAnEmptyMountSnapshotIsPublished(t *testing.T) {
	byPath := fakeNode(t)
	host := writeHostRoot(t, "21 27 0:20 / /proc rw,nosuid,relatime shared:5 - proc proc rw\n")
	s := &recordingSink{}
	c := New(Config{
		InventoryInterval: time.Hour, BindingInterval: time.Hour, MountInterval: 20 * time.Millisecond,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveCRI(t), HostRoot: host,
	}, s)
	runUntil(t, c, func() bool { _, _, _, _, m := s.counts(); return m >= 1 })
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.mounts[0]) != 0 {
		t.Errorf("mounts = %+v, want the empty snapshot", s.mounts[0])
	}
}

func TestListContainersFailsOnAnInspectErrorOtherThanNotFound(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"slow"}]`))
	})
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "daemon busy", http.StatusInternalServerError)
	})
	sock := filepath.Join(t.TempDir(), "docker.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Close()

	got, err := newDockerClient(sock).ListContainers(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "inspect slow") {
		t.Errorf("containers = %+v, %v; a running container left out would be ended at the gateway", got, err)
	}
	// A container gone between list and inspect (404) is skipped, as serveDocker's "gone" shows.
	if got, err := newDockerClient(serveDocker(t)).ListContainers(context.Background()); err != nil || len(got) != 2 {
		t.Errorf("containers = %+v, %v", got, err)
	}
}

func TestReadSpurScriptReadsTheWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spur_job.sh")
	body := strings.Repeat("echo line\n", 2000)
	mustWrite(t, path, body)
	if got := readSpurScript(path); got != body {
		t.Errorf("read %d bytes, want %d", len(got), len(body))
	}
}

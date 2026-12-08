/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// withTool puts a script of the given name in front of PATH.
func withTool(t *testing.T, name, body string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestInventoryKeepsTheDevicesOfAFailedType(t *testing.T) {
	byPath := fakeNode(t)
	ctx := context.Background()
	good := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)

	withTool(t, "amd-smi", "echo 'driver reset' >&2; exit 1\n")
	failed := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)
	if !failed.failed[deviceTypeGPU] || failed.failed[deviceTypeRDMA] {
		t.Fatalf("failed types = %v, want gpu only", failed.failed)
	}
	failed.keepFailedFrom(good)
	types := map[string]int{}
	for _, d := range failed.Devices {
		types[d.DeviceType]++
	}
	if types[deviceTypeGPU] != 2 || types[deviceTypeRDMA] != 1 {
		t.Errorf("devices by type = %v, want the 2 previous GPUs and the fresh RDMA device", types)
	}
	if m, ok := failed.Match("/dev/dri/card1"); !ok || m.Address != "0000:05:00.0" {
		t.Errorf("card1 resolves to %+v, %v; bindings must keep finding the GPU", m, ok)
	}

	first := collectInventory(ctx, NewCommandExecutor(), "node-a", byPath)
	first.keepFailedFrom(nil)
	for _, d := range first.Devices {
		if d.DeviceType == deviceTypeGPU {
			t.Errorf("a first inventory has nothing to keep, got %+v", d)
		}
	}
}

func TestExecuteStopsWithTheContext(t *testing.T) {
	t.Setenv("DEVICE_EXPORTER_USE_NSENTER", "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewCommandExecutor().Execute(ctx, "sleep", "30")
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Errorf("err = %v, want the command stopped", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("a hung command held the collector for %s", took)
	}
}

func TestCollectPodDevicesFailsOnARuntimeError(t *testing.T) {
	byPath := fakeNode(t)
	inv := collectInventory(context.Background(), NewCommandExecutor(), "node-a", byPath)
	for name, brk := range map[string]func(*fakeRuntime){
		"list": func(rt *fakeRuntime) { rt.listErr = status.Error(codes.DeadlineExceeded, "slow") },
		"status": func(rt *fakeRuntime) {
			rt.statusErr = map[string]error{"c2": status.Error(codes.Unavailable, "restarting")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rt := criRuntime()
			brk(rt)
			cri, err := NewCRIClient(context.Background(), serveRuntime(t, rt))
			if err != nil {
				t.Fatal(err)
			}
			defer cri.Close()
			if got, err := collectPodDevices(context.Background(), cri, inv, "node-a"); err == nil || got != nil {
				t.Errorf("bindings = %+v, %v; want an error", got, err)
			}
		})
	}
}

func TestCollectContainersWithAndWithoutGPUOccupancy(t *testing.T) {
	byPath := fakeNode(t)
	sock := serveDocker(t)
	ex := NewCommandExecutor()
	inv := collectInventory(context.Background(), ex, "node-a", byPath)

	got, err := collectContainers(context.Background(), newDockerClient(sock), ex, inv, "node-a")
	if err != nil || len(got) != 2 {
		t.Fatalf("containers = %+v, %v", got, err)
	}
	for _, c := range got {
		if c.ContainerID == containerA &&
			(strings.Contains(c.InspectJSON, "hf_secret") || !strings.Contains(c.InspectJSON, `"Env":["HF_TOKEN","PATH","EMPTY"]`)) {
			t.Errorf("inspect = %s, want the variable names without their values", c.InspectJSON)
		}
	}

	withTool(t, "amd-smi", "exit 1\n")
	if got, err := collectContainers(context.Background(), newDockerClient(sock), ex, inv, "node-a"); err == nil || got != nil {
		t.Errorf("containers = %+v, %v; a GPU node without occupancy must not report empty addresses", got, err)
	}
	if got, err := collectContainers(context.Background(), newDockerClient(sock), ex, &Inventory{}, "node-a"); err != nil || len(got) != 2 {
		t.Errorf("containers = %+v, %v; a node without GPUs needs no amd-smi", got, err)
	}
}

func TestRedactInspect(t *testing.T) {
	if got := redactInspect([]byte("{not json")); got != "null" {
		t.Errorf("redactInspect(invalid) = %q", got)
	}
	if got := redactInspect([]byte(`{"Id":"x","Config":{"Image":"i"}}`)); got != `{"Config":{"Image":"i"},"Id":"x"}` {
		t.Errorf("redactInspect(no env) = %q", got)
	}
}

func TestStartDoesNotPublishASnapshotItCouldNotTake(t *testing.T) {
	byPath := fakeNode(t)
	rt := criRuntime()
	rt.listErr = status.Error(codes.Unavailable, "containerd restarting")
	s := &recordingSink{}
	c := New(Config{
		InventoryInterval: 20 * time.Millisecond, BindingInterval: 20 * time.Millisecond, MountInterval: time.Hour,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveRuntime(t, rt),
	}, s)
	runUntil(t, c, func() bool { d, _, _, _, _ := s.counts(); return d >= 3 })
	if _, b, _, _, _ := s.counts(); b != 0 {
		t.Errorf("%d binding snapshots published while the runtime failed", b)
	}
}

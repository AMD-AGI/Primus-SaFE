/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestCollectInventoryReadsGPUsAndRDMA(t *testing.T) {
	byPath := fakeNode(t)
	inv := collectInventory(context.Background(), NewCommandExecutor(), "node-a", byPath)

	var got []string
	for _, d := range inv.Devices {
		got = append(got, d.DeviceType+"@"+d.Address+" "+d.Attributes["index"]+d.Attributes["ifname"]+" vram="+d.Attributes["vram_mb"])
	}
	sort.Strings(got)
	want := []string{"gpu@0000:05:00.0 0 vram=196608", "gpu@0000:15:00.0 1 vram=", "rdma@0000:0c:00.0 mlx5_0 vram="}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("devices = %v, want %v", got, want)
	}
	for path, want := range map[string]string{
		"/dev/dri/card1":          "gpu@0000:05:00.0",
		"/dev/dri/renderD128":     "gpu@0000:05:00.0",
		"/dev/infiniband/uverbs3": "rdma@0000:0c:00.0",
		"/dev/infiniband/uverbs4": "",
		"/dev/null":               "",
	} {
		m, ok := inv.Match(path)
		got := ""
		if ok {
			got = m.DeviceType + "@" + m.Address
		}
		if got != want {
			t.Errorf("Match(%s) = %q, want %q", path, got, want)
		}
	}
}

func TestInventoryWithoutToolsIsEmpty(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	inv := collectInventory(context.Background(), NewCommandExecutor(), "node-a", t.TempDir())
	if len(inv.Devices) != 0 {
		t.Errorf("devices = %+v, want none", inv.Devices)
	}
	if _, err := GetGPUStaticInfo(context.Background(), NewCommandExecutor()); err == nil {
		t.Error("GetGPUStaticInfo succeeded without amd-smi")
	}
}

func TestCollectPodDevicesBindsEachPodDeviceOnce(t *testing.T) {
	byPath := fakeNode(t)
	sock := serveCRI(t)
	inv := collectInventory(context.Background(), NewCommandExecutor(), "node-a", byPath)
	cri, err := NewCRIClient(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	defer cri.Close()

	bindings, err := collectPodDevices(context.Background(), cri, inv, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range bindings {
		got = append(got, b.PodUID+" "+b.PodNamespace+"/"+b.PodName+" "+b.ContainerID+" "+b.DeviceType+"@"+b.Address)
	}
	sort.Strings(got)
	want := []string{"pod-1 team/train-0 c1 gpu@0000:05:00.0", "pod-1 team/train-0 c1 rdma@0000:0c:00.0"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("bindings = %v, want %v", got, want)
	}
}

func TestCollectPodDevicesWithoutARuntimeIsEmpty(t *testing.T) {
	cri, err := NewCRIClient(context.Background(), "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer cri.Close()
	if got, err := collectPodDevices(context.Background(), cri, &Inventory{}, "node-a"); err == nil || got != nil {
		t.Errorf("bindings = %+v, %v; want an error, since an empty list would end every binding", got, err)
	}
}

func TestCollectContainersAttributesGPUsAndJobs(t *testing.T) {
	byPath := fakeNode(t)
	sock := serveDocker(t)
	ex := NewCommandExecutor()
	inv := collectInventory(context.Background(), ex, "node-a", byPath)

	got, err := collectContainers(context.Background(), newDockerClient(sock), ex, inv, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("containers = %+v, want A and B", got)
	}
	byID := map[string]int{}
	for i, c := range got {
		byID[c.ContainerID] = i
	}
	a, b := got[byID[containerA]], got[byID[containerB]]
	if a.Name != "train" || a.Image != "train:1" || !a.GPU || a.PID != 4242 || a.JobID != "7001" ||
		strings.Join(a.Addresses, ",") != "0000:05:00.0" || !strings.Contains(a.InspectJSON, `"Pid":4242`) {
		t.Errorf("container A = %+v", a)
	}
	if b.GPU || len(b.Addresses) != 0 || b.JobID != "8001" {
		t.Errorf("container B = %+v", b)
	}

	if got, err := collectContainers(context.Background(), newDockerClient(filepath.Join(t.TempDir(), "none.sock")), ex, inv, "node-a"); err == nil || got != nil {
		t.Errorf("containers without docker = %+v, %v; want an error", got, err)
	}
}

func TestStartInDockerModePublishesInventoryContainersAndJobs(t *testing.T) {
	byPath := fakeNode(t)
	t.Setenv("NODE_NAME", "node-a")
	spool := t.TempDir()
	mustMkdir(t, filepath.Join(spool, "job7001"))
	mustWrite(t, filepath.Join(spool, "job7001", "spur_job.sh"), "#!/bin/sh\ntrain\n")
	host := writeHostRoot(t, "36 27 0:50 / / rw,relatime shared:1 - xfs /dev/nvme0n1 rw\n")

	s := &recordingSink{}
	c := New(Config{
		InventoryInterval: 20 * time.Millisecond, BindingInterval: 20 * time.Millisecond, MountInterval: 20 * time.Millisecond,
		DriByPath: byPath, Mode: ModeDocker, DockerSocket: serveDocker(t),
		SpurPluginEnabled: true, SpurSpoolDir: spool, HostRoot: host,
	}, s)
	if c.NodeName() != "node-a" || c.GetExecutor() == nil {
		t.Errorf("node %q, executor %v", c.NodeName(), c.GetExecutor())
	}
	if c.Devices() != nil {
		t.Error("devices before the first inventory")
	}
	runUntil(t, c, func() bool {
		d, _, ctr, jobs, _ := s.counts()
		return d >= 2 && ctr >= 2 && jobs >= 2
	})
	if n := len(c.Devices()); n != 3 {
		t.Errorf("Devices() = %d, want 3", n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs[0]) != 1 || s.jobs[0][0].JobID != "7001" || len(s.containers[0]) != 2 {
		t.Errorf("jobs %+v containers %d", s.jobs[0], len(s.containers[0]))
	}
}

func TestStartInCRIModePublishesBindingsAndSurvivesSinkErrors(t *testing.T) {
	byPath := fakeNode(t)
	s := &recordingSink{err: context.DeadlineExceeded}
	c := New(Config{
		InventoryInterval: 20 * time.Millisecond, BindingInterval: 20 * time.Millisecond, MountInterval: time.Hour,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveCRI(t),
	}, s)
	runUntil(t, c, func() bool {
		d, b, _, _, _ := s.counts()
		return d >= 2 && b >= 2
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bindings[0]) != 2 {
		t.Errorf("bindings = %+v", s.bindings[0])
	}
}

// runUntil starts c and stops it once cond holds; Start must then return nil.
func runUntil(t *testing.T, c *Collector, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the collector did not publish in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start returned %v", err)
	}
}

func TestDefaultConfigReadsTheEnvironment(t *testing.T) {
	for k, v := range map[string]string{
		"DEVICE_EXPORTER_DRI_BY_PATH": "/x/by-path", "DEVICE_EXPORTER_CRI_ENDPOINT": "unix:///x/cri.sock",
		"DEVICE_EXPORTER_MODE": "Docker", "DEVICE_EXPORTER_DOCKER_SOCKET": "/x/docker.sock",
		"DEVICE_EXPORTER_SPUR_PLUGIN_ENABLED": "on", "DEVICE_EXPORTER_SPUR_SPOOL_DIR": "/x/spur", "DEVICE_EXPORTER_HOST_ROOT": "/host",
	} {
		t.Setenv(k, v)
	}
	cfg := DefaultConfig()
	if cfg.DriByPath != "/x/by-path" || cfg.CRIEndpoint != "unix:///x/cri.sock" || cfg.Mode != ModeDocker ||
		cfg.DockerSocket != "/x/docker.sock" || !cfg.SpurPluginEnabled || cfg.SpurSpoolDir != "/x/spur" || cfg.HostRoot != "/host" {
		t.Errorf("config = %+v", cfg)
	}
	for v, want := range map[string]bool{"1": true, "YES": true, " enabled ": true, "off": false, "": false} {
		if parseBool(v) != want {
			t.Errorf("parseBool(%q) != %v", v, want)
		}
	}
}

func TestNodeNameFallsBackToTheHostname(t *testing.T) {
	t.Setenv("NODE_NAME", "")
	host, _ := os.Hostname()
	if got := nodeNameFromEnv(); got != host {
		t.Errorf("nodeNameFromEnv() = %q, want %q", got, host)
	}
}

func TestCommandExecutor(t *testing.T) {
	t.Setenv("DEVICE_EXPORTER_USE_NSENTER", "false")
	t.Setenv("DEVICE_EXPORTER_NSENTER_TARGET", "7")
	e := NewCommandExecutor()
	if e.IsNsenterEnabled() || e.nsenterTarget != 7 {
		t.Errorf("executor = %+v", e)
	}
	if out, err := e.Execute(context.Background(), "sh", "-c", "echo hello"); err != nil || strings.TrimSpace(string(out)) != "hello" {
		t.Errorf("Execute = %q, %v", out, err)
	}
	if _, err := e.Execute(context.Background(), "sh", "-c", "echo broken >&2; exit 3"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("a failing command returned %v", err)
	}

	t.Setenv("DEVICE_EXPORTER_USE_NSENTER", "true")
	if e := NewCommandExecutor(); !e.IsNsenterEnabled() {
		t.Error("nsenter not enabled")
	} else {
		// Without the rights to enter PID 1's namespaces this fails; either way it must not hang or panic.
		_, _ = e.Execute(context.Background(), "true")
	}
	t.Setenv("DEVICE_EXPORTER_USE_NSENTER", "auto")
	e = NewCommandExecutor()
	if e.IsNsenterEnabled() != e.detectContainerEnvironment() {
		t.Error("auto did not follow the container detection")
	}
}

func TestGPUIndexToAddressSkipsOtherDevices(t *testing.T) {
	if got := gpuIndexToAddress(nil); len(got) != 0 {
		t.Errorf("nil inventory = %v", got)
	}
	byPath := fakeNode(t)
	got := gpuIndexToAddress(collectInventory(context.Background(), NewCommandExecutor(), "node-a", byPath))
	if len(got) != 2 || got[0] != "0000:05:00.0" || got[1] != "0000:15:00.0" {
		t.Errorf("gpuIndexToAddress = %v", got)
	}
	if itoa(0) != "0" || itoa(4242) != "4242" {
		t.Error("itoa")
	}
}

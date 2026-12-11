/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/gpumem"
)

// The gpumem fixture node: containers aaaa... (train-0/trainer) and bbbb... (ray-head-0/ray-head) hold GPU memory.
var (
	gpumemKFD  = filepath.Join("..", "gpumem", "testdata", "node", "sys", "class", "kfd", "kfd")
	gpumemProc = filepath.Join("..", "gpumem", "testdata", "node", "proc")
)

func gpuMemoryRuntime() *fakeRuntime {
	pod := func(id, uid, ns, name, ctr string) *runtimeapi.Container {
		return &runtimeapi.Container{
			Id:       id,
			Metadata: &runtimeapi.ContainerMetadata{Name: ctr},
			Labels:   map[string]string{criLabelPodUID: uid, criLabelPodNamespace: ns, criLabelPodName: name, criLabelContainerName: ctr},
		}
	}
	return &fakeRuntime{containers: []*runtimeapi.Container{
		pod(strings.Repeat("a", 64), "0f3c2d1e-1111-2222-3333-444455556666", "team-a", "train-0", "trainer"),
		pod(strings.Repeat("b", 64), "7d1e0000-aaaa-bbbb-cccc-ddddeeeeffff", "team-b", "ray-head-0", "ray-head"),
		// Not a pod's container: left out.
		{Id: strings.Repeat("f", 64), Metadata: &runtimeapi.ContainerMetadata{Name: "standalone"}},
		// No metadata: the name comes from the kubelet's label.
		{Id: "c-label", Labels: map[string]string{criLabelPodUID: "uid-3", criLabelPodNamespace: "ns", criLabelPodName: "p", criLabelContainerName: "from-label"}},
	}}
}

func TestCRIContainerIndex(t *testing.T) {
	cri, err := NewCRIClient(context.Background(), serveRuntime(t, gpuMemoryRuntime()))
	if err != nil {
		t.Fatal(err)
	}
	defer cri.Close()
	got, err := criContainerIndex(context.Background(), cri)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]gpumem.Container{
		strings.Repeat("a", 64): {PodUID: "0f3c2d1e-1111-2222-3333-444455556666", Namespace: "team-a", Pod: "train-0", Name: "trainer"},
		strings.Repeat("b", 64): {PodUID: "7d1e0000-aaaa-bbbb-cccc-ddddeeeeffff", Namespace: "team-b", Pod: "ray-head-0", Name: "ray-head"},
		"c-label":               {PodUID: "uid-3", Namespace: "ns", Pod: "p", Name: "from-label"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("index = %+v, want %+v", got, want)
	}

	rt := gpuMemoryRuntime()
	rt.listErr = errors.New("runtime down")
	broken, err := NewCRIClient(context.Background(), serveRuntime(t, rt))
	if err != nil {
		t.Fatal(err)
	}
	defer broken.Close()
	if got, err := criContainerIndex(context.Background(), broken); err == nil || got != nil {
		t.Errorf("index of a failing runtime = %+v, %v", got, err)
	}
}

func TestStartInCRIModeExportsGPUMemory(t *testing.T) {
	byPath := fakeNode(t)
	c := New(Config{
		InventoryInterval: time.Hour, BindingInterval: time.Hour, MountInterval: time.Hour,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveRuntime(t, gpuMemoryRuntime()),
		GPUMemoryEnabled: true, GPUMemoryInterval: 20 * time.Millisecond, GPUMemoryMaxContainers: 256,
		KFDRoot: gpumemKFD, ProcRoot: gpumemProc,
	}, &recordingSink{})
	if c.GPUMemory() == nil {
		t.Fatal("GPU memory is off")
	}
	var families map[string]*dto.MetricFamily
	runUntil(t, c, func() bool {
		families = gather(t, c.GPUMemory())
		return gaugeValue(families, "device_exporter_gpu_vram_collect_success") == 1
	})
	if n := len(families["gpu_container_vram_bytes"].GetMetric()); n != 3 {
		t.Errorf("container series = %d, want 3", n)
	}
	if n := len(families["gpu_process_vram_bytes"].GetMetric()); n != 4 {
		t.Errorf("process series = %d, want 4", n)
	}
	for _, m := range families["gpu_container_vram_bytes"].GetMetric() {
		labels := map[string]string{}
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["node"] == "" || labels["pod_uid"] == "" || labels["namespace"] == "" || labels["pod"] == "" || labels["container"] == "" {
			t.Errorf("series without its pod: %v", labels)
		}
	}
}

func TestGPUMemoryFailureDoesNotStopTheOtherCollections(t *testing.T) {
	byPath := fakeNode(t)
	s := &recordingSink{}
	c := New(Config{
		InventoryInterval: 20 * time.Millisecond, BindingInterval: 20 * time.Millisecond, MountInterval: time.Hour,
		DriByPath: byPath, Mode: ModeCRI, CRIEndpoint: serveCRI(t),
		GPUMemoryEnabled: true, GPUMemoryInterval: 20 * time.Millisecond,
		KFDRoot: filepath.Join(t.TempDir(), "no-kfd"), ProcRoot: gpumemProc,
	}, s)
	runUntil(t, c, func() bool {
		d, b, _, _, _ := s.counts()
		return d >= 2 && b >= 2
	})
	families := gather(t, c.GPUMemory())
	if gaugeValue(families, "device_exporter_gpu_vram_collect_success") != 0 || families["gpu_container_vram_bytes"] != nil {
		t.Errorf("a node without KFD exports %v", families)
	}
}

func TestGPUMemoryIsOffInDockerModeAndWhenDisabled(t *testing.T) {
	if c := New(Config{Mode: ModeDocker, GPUMemoryEnabled: true}, &recordingSink{}); c.GPUMemory() != nil {
		t.Error("GPU memory on in docker mode")
	}
	if c := New(Config{Mode: ModeCRI}, &recordingSink{}); c.GPUMemory() != nil {
		t.Error("GPU memory on while disabled")
	}
	if c := New(Config{Mode: ModeCRI, GPUMemoryEnabled: true}, &recordingSink{}); c.GPUMemory() == nil || c.cfg.GPUMemoryInterval != 15*time.Second {
		t.Errorf("an unset interval = %v, want the 15s default", c.cfg.GPUMemoryInterval)
	}
}

func TestDefaultConfigReadsTheGPUMemorySettings(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.GPUMemoryEnabled || cfg.GPUMemoryInterval != 15*time.Second || cfg.GPUMemoryMaxContainers != gpumem.DefaultMaxContainers ||
		cfg.KFDRoot != gpumem.DefaultKFDRoot || cfg.ProcRoot != "/proc" {
		t.Errorf("defaults = %+v", cfg)
	}
	for k, v := range map[string]string{
		"DEVICE_EXPORTER_GPU_MEMORY_ENABLED": "false", "DEVICE_EXPORTER_GPU_MEMORY_MAX_CONTAINERS": "8",
		"DEVICE_EXPORTER_KFD_ROOT": "/x/kfd", "DEVICE_EXPORTER_PROC_ROOT": "/host/proc",
	} {
		t.Setenv(k, v)
	}
	cfg = DefaultConfig()
	if cfg.GPUMemoryEnabled || cfg.GPUMemoryMaxContainers != 8 || cfg.KFDRoot != "/x/kfd" || cfg.ProcRoot != "/host/proc" {
		t.Errorf("config = %+v", cfg)
	}
	t.Setenv("DEVICE_EXPORTER_GPU_MEMORY_MAX_CONTAINERS", "-1")
	if cfg = DefaultConfig(); cfg.GPUMemoryMaxContainers != gpumem.DefaultMaxContainers {
		t.Errorf("a negative limit = %d, want the default", cfg.GPUMemoryMaxContainers)
	}
}

func gather(t *testing.T, c prometheus.Collector) map[string]*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*dto.MetricFamily{}
	for _, f := range families {
		out[f.GetName()] = f
	}
	return out
}

// gaugeValue is the value of a single-series gauge, -1 when it is absent.
func gaugeValue(families map[string]*dto.MetricFamily, name string) float64 {
	f := families[name]
	if f == nil || len(f.GetMetric()) != 1 {
		return -1
	}
	return f.GetMetric()[0].GetGauge().GetValue()
}

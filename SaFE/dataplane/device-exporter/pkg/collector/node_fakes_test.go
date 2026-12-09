/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// A node with two GPUs (0000:05:00.0 with card1/renderD128, 0000:15:00.0 without a /dev/dri entry),
// a GPU without a BDF, an RDMA device mlx5_0 at 0000:0c:00.0 behind uverbs3, and mlx5_9 with no PCIe
// address.
const (
	amdSmiStatic = `WARNING: preamble the parser must skip
[{"gpu":0,"asic":{"market_name":"MI300X","vendor_name":"AMD","device_id":"0x74a1","asic_serial":"S0"},
  "bus":{"bdf":"0000:05:00.0"},"numa":{"node":0},"vram":{"type":"HBM","size":{"value":192,"unit":"GB"}}},
 {"gpu":1,"asic":{"market_name":"MI300X","asic_serial":"S1"},"bus":{"bdf":"0000:15:00.0"},"numa":{"node":1},
  "vram":{"type":"HBM","size":"N/A"}},
 {"gpu":2,"bus":{"bdf":""}}]`
	amdSmiProcess = `[{"gpu":0,"process_list":[{"process_info":{"pid":4242}}]},
 {"gpu":1,"process_list":[{"process_info":"No running processes detected"}]},
 {"gpu":7,"process_list":[{"process_info":{"pid":9}}]}]`
	rdmaShow = `[{"ifindex":1,"ifname":"mlx5_0","node_type":"ca","fw":"28.1","node_guid":"g0","sys_image_guid":"s0"},
 {"ifindex":2,"ifname":"mlx5_9","node_type":"ca"}]`

	containerA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	containerB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeNode puts amd-smi and rdma on PATH, and a fake /dev/dri/by-path, sysfs and /proc in place.
// It returns the by-path directory.
func fakeNode(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	scripts := map[string]string{
		"amd-smi": "case \"$1\" in\nstatic) cat <<'EOF'\n" + amdSmiStatic + "\nEOF\n;;\nprocess) cat <<'EOF'\n" + amdSmiProcess + "\nEOF\n;;\n*) exit 2;;\nesac\n",
		"rdma":    "cat <<'EOF'\n" + rdmaShow + "\nEOF\n",
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DEVICE_EXPORTER_USE_NSENTER", "")

	byPath := t.TempDir()
	for name, target := range map[string]string{"pci-0000:05:00.0-card": "../card1", "pci-0000:05:00.0-render": "../renderD128"} {
		if err := os.Symlink(target, filepath.Join(byPath, name)); err != nil {
			t.Fatal(err)
		}
	}

	sys := t.TempDir()
	mustMkdir(t, filepath.Join(sys, "infiniband", "mlx5_0"))
	mustMkdir(t, filepath.Join(sys, "infiniband", "mlx5_9"))
	if err := os.Symlink("../../../devices/pci0000:00/0000:0c:00.0", filepath.Join(sys, "infiniband", "mlx5_0", "device")); err != nil {
		t.Fatal(err)
	}
	for dir, dev := range map[string]string{"uverbs3": "mlx5_0", "uverbs4": "mlx5_9", "uverbs5": "mlx5_7"} {
		mustMkdir(t, filepath.Join(sys, "infiniband_verbs", dir))
		mustWrite(t, filepath.Join(sys, "infiniband_verbs", dir, "ibdev"), dev+"\n")
	}
	mustMkdir(t, filepath.Join(sys, "infiniband_verbs", "abi_version"))
	oldIB, oldVerbs := sysfsInfinibandPath, sysfsInfinibandVerbsPath
	sysfsInfinibandPath, sysfsInfinibandVerbsPath = filepath.Join(sys, "infiniband"), filepath.Join(sys, "infiniband_verbs")

	proc := t.TempDir()
	mustMkdir(t, filepath.Join(proc, "4242"))
	mustWrite(t, filepath.Join(proc, "4242", "cgroup"), "0::/system.slice/docker-"+containerA+".scope/spur/job_7001\n")
	mustMkdir(t, filepath.Join(proc, "5151"))
	mustWrite(t, filepath.Join(proc, "5151", "cgroup"), "0::/spur/job_8001/task\n")
	oldProc := procRoot
	procRoot = proc

	t.Cleanup(func() {
		sysfsInfinibandPath, sysfsInfinibandVerbsPath, procRoot = oldIB, oldVerbs, oldProc
	})
	return byPath
}

// fakeRuntime is a CRI RuntimeService serving a fixed set of containers. listErr fails the list; statusErr fails the
// status of the containers it names.
type fakeRuntime struct {
	runtimeapi.UnimplementedRuntimeServiceServer
	containers []*runtimeapi.Container
	statuses   map[string]*runtimeapi.ContainerStatusResponse
	listErr    error
	statusErr  map[string]error
}

func (f *fakeRuntime) ListContainers(context.Context, *runtimeapi.ListContainersRequest) (*runtimeapi.ListContainersResponse, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return &runtimeapi.ListContainersResponse{Containers: f.containers}, nil
}

func (f *fakeRuntime) ContainerStatus(_ context.Context, req *runtimeapi.ContainerStatusRequest) (*runtimeapi.ContainerStatusResponse, error) {
	if err := f.statusErr[req.ContainerId]; err != nil {
		return nil, err
	}
	if s, ok := f.statuses[req.ContainerId]; ok {
		return s, nil
	}
	return nil, status.Error(codes.NotFound, "no such container")
}

func podContainer(podUID string, devices ...string) *runtimeapi.ContainerStatusResponse {
	var devs []map[string]string
	for _, d := range devices {
		devs = append(devs, map[string]string{"path": d})
	}
	info, _ := json.Marshal(map[string]any{"runtimeSpec": map[string]any{"linux": map[string]any{"devices": devs}}})
	labels := map[string]string{criLabelPodName: "train-0", criLabelPodNamespace: "team"}
	if podUID != "" {
		labels[criLabelPodUID] = podUID
	}
	return &runtimeapi.ContainerStatusResponse{Status: &runtimeapi.ContainerStatus{Labels: labels}, Info: map[string]string{"info": string(info)}}
}

// serveCRI serves a pod whose two containers share card1, plus containers the collector must skip.
func serveCRI(t *testing.T) string {
	t.Helper()
	return serveRuntime(t, criRuntime())
}

// criRuntime is the runtime serveCRI serves, for a test to break before serving it.
func criRuntime() *fakeRuntime {
	rt := &fakeRuntime{statuses: map[string]*runtimeapi.ContainerStatusResponse{
		"c1": podContainer("pod-1", "/dev/dri/card1", "/dev/infiniband/uverbs3", "/dev/null"),
		"c2": podContainer("pod-1", "/dev/dri/renderD128"),
		"c3": podContainer("", "/dev/dri/card1"),
		"c4": {Status: &runtimeapi.ContainerStatus{Labels: map[string]string{criLabelPodUID: "pod-2"}}, Info: map[string]string{"info": "{not json"}},
		"c5": {Status: &runtimeapi.ContainerStatus{Labels: map[string]string{criLabelPodUID: "pod-3"}}, Info: map[string]string{"info": `{"runtimeSpec":{}}`}},
		"c6": {Status: &runtimeapi.ContainerStatus{Labels: map[string]string{criLabelPodUID: "pod-4"}}},
		"c7": {},
	}}
	for _, id := range []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "gone"} {
		rt.containers = append(rt.containers, &runtimeapi.Container{Id: id})
	}
	return rt
}

func serveRuntime(t *testing.T, rt *fakeRuntime) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "cri.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	runtimeapi.RegisterRuntimeServiceServer(srv, rt)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return sock
}

// serveDocker serves a GPU container A (pid 4242) and a CPU container B (pid 5151) on a unix socket.
func serveDocker(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"` + containerA + `"},{"Id":"` + containerB + `"},{"Id":"gone"}]`))
	})
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
		switch id {
		case containerA:
			_, _ = w.Write([]byte(`{"Id":"` + containerA + `","Name":"/train","State":{"Status":"running","Pid":4242},
				"Config":{"Image":"train:1","Env":["HF_TOKEN=hf_secret","PATH=/usr/bin","EMPTY="]},"HostConfig":{"Devices":[{"PathOnHost":"/dev/kfd"}]}}`))
		case containerB:
			_, _ = w.Write([]byte(`{"Id":"` + containerB + `","Name":"/etl","State":{"Status":"running","Pid":5151},
				"Config":{"Image":"etl:1"},"HostConfig":{"Devices":[]}}`))
		default:
			http.Error(w, "no such container", http.StatusNotFound)
		}
	})
	sock := filepath.Join(t.TempDir(), "docker.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// recordingSink records what the collector publishes, failing every call while err is set.
type recordingSink struct {
	mu         sync.Mutex
	err        error
	devices    [][]model.Device
	bindings   [][]model.PodDevice
	containers [][]model.Container
	jobs       [][]model.SpurJob
	mounts     [][]model.Mount
}

func (s *recordingSink) PublishDevices(_ context.Context, v []model.Device) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices = append(s.devices, v)
	return s.err
}

func (s *recordingSink) PublishPodDevices(_ context.Context, v []model.PodDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings = append(s.bindings, v)
	return s.err
}

func (s *recordingSink) PublishContainers(_ context.Context, v []model.Container) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.containers = append(s.containers, v)
	return s.err
}

func (s *recordingSink) PublishSpurJobs(_ context.Context, v []model.SpurJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, v)
	return s.err
}

func (s *recordingSink) PublishMounts(_ context.Context, v []model.Mount) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mounts = append(s.mounts, v)
	return s.err
}

func (s *recordingSink) counts() (devices, bindings, containers, jobs, mounts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.devices), len(s.bindings), len(s.containers), len(s.jobs), len(s.mounts)
}

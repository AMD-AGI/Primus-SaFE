/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package enrich

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// writeTask writes the status and cgroup files of a task under root, leaving out an empty one.
func writeTask(t *testing.T, root string, tid, status, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, tid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if status != "" {
		_ = os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644)
	}
	if cgroup != "" {
		_ = os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644)
	}
}

// A task's process and containers come from its status and cgroup, with either cgroup driver and version.
func TestNodeTask(t *testing.T) {
	root := t.TempDir()
	systemd := "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1b2c3d4e_5f60_7182_93a4_b5c6d7e8f901.slice/cri-containerd-" + trainID + ".scope\n"
	writeTask(t, root, "3001", "Name:\tpython3\nState:\tS (sleeping)\nTgid:\t3000\nPid:\t3001\n", systemd)
	v1 := "12:memory:/kubepods/pod1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901/" + trainID + "\n11:cpu:/kubepods/pod1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901/" + trainID + "\n"
	writeTask(t, root, "3002", "State:\tZ (zombie)\nTgid:\t3000\n", v1)
	writeTask(t, root, "3003", "State:\tZ (zombie)\nTgid:\t3000\n", "0::/\n")
	writeTask(t, root, "3004", "State:\tR (running)\nTgid:\tnope\nno colon\n", "0::/system.slice/sshd.service\n")
	writeTask(t, root, "3005", "State:\tR (running)\n", "")
	n := &Node{ProcRoot: root}

	task, ok := n.Task(3001)
	if !ok || task.PID != 3000 || !slices.Equal(task.ContainerIDs, []string{trainID}) || task.PodUID != "1b2c3d4e-5f60-7182-93a4-b5c6d7e8f901" {
		t.Errorf("%+v %v", task, ok)
	}
	if task, ok = n.Task(3002); !ok || len(task.ContainerIDs) != 1 {
		t.Errorf("a zombie still in its container's cgroup, and cgroup v1: %+v %v", task, ok)
	}
	if _, ok = n.Task(3003); ok {
		t.Error("a zombie out of its container is gone")
	}
	if task, ok = n.Task(3004); !ok || task.PID != 3004 || task.ContainerIDs != nil {
		t.Errorf("a host process: %+v %v", task, ok)
	}
	for _, tid := range []int64{3005, 9999} {
		if _, ok := n.Task(tid); ok {
			t.Errorf("task %d", tid)
		}
	}
	if task, _ = n.Task(3001); !task.Started.IsZero() {
		t.Errorf("no stat, no start: %v", task.Started)
	}
}

// A task's start is the node's boot time and the task's start after boot, in clock ticks; not known when either
// cannot be read.
func TestNodeTaskStart(t *testing.T) {
	root := t.TempDir()
	n := &Node{ProcRoot: root}
	writeTask(t, root, "3001", "State:\tS (sleeping)\nTgid:\t3000\n", "0::/\n")
	stat := "3001 (python3 (x) y) S 1 3001 3001 0 -1 4194560 100 0 0 0 5 1 0 0 20 0 1 0 12345 1000 10\n"
	_ = os.WriteFile(filepath.Join(root, "3001", "stat"), []byte(stat), 0o644)
	if task, _ := n.Task(3001); !task.Started.IsZero() {
		t.Errorf("no boot time: %v", task.Started)
	}
	_ = os.WriteFile(filepath.Join(root, "stat"), []byte("cpu  1 2 3\nbtime 1798000000\nprocesses 9\n"), 0o644)
	if task, _ := n.Task(3001); !task.Started.Equal(time.Unix(1798000000, 0).Add(123450 * time.Millisecond)) {
		t.Errorf("started %v", task.Started)
	}
	for _, bad := range []string{"3001 (python3 S 1", "3001 (x) S 1 2", "3001 (x) S 1 3001 3001 0 -1 4194560 100 0 0 0 5 1 0 0 20 0 1 0 soon 1 1\n"} {
		_ = os.WriteFile(filepath.Join(root, "3001", "stat"), []byte(bad), 0o644)
		if task, _ := n.Task(3001); !task.Started.IsZero() {
			t.Errorf("%q: %v", bad, task.Started)
		}
	}
}

// fakeRuntime answers the two CRI calls Node makes.
type fakeRuntime struct {
	runtimeapi.RuntimeServiceClient
	containers []*runtimeapi.Container
	listErr    error
	sandboxErr error
}

// ListContainers lists the containers with the filter's id, and fails with listErr.
func (f *fakeRuntime) ListContainers(_ context.Context, in *runtimeapi.ListContainersRequest, _ ...grpc.CallOption) (*runtimeapi.ListContainersResponse, error) {
	var out []*runtimeapi.Container
	for _, c := range f.containers {
		if c.Id == in.GetFilter().GetId() {
			out = append(out, c)
		}
	}
	return &runtimeapi.ListContainersResponse{Containers: out}, f.listErr
}

// PodSandboxStatus gives every sandbox the workload id train, or fails with sandboxErr.
func (f *fakeRuntime) PodSandboxStatus(_ context.Context, in *runtimeapi.PodSandboxStatusRequest, _ ...grpc.CallOption) (*runtimeapi.PodSandboxStatusResponse, error) {
	if f.sandboxErr != nil {
		return nil, f.sandboxErr
	}
	return &runtimeapi.PodSandboxStatusResponse{Status: &runtimeapi.PodSandboxStatus{Id: in.PodSandboxId,
		Labels: map[string]string{workloadIDLabel: "train", "app": "x"}}}, nil
}

// A container's pod comes from its labels and its workload id from its sandbox's; each lookup's result is observed.
func TestNodeContainer(t *testing.T) {
	rt := &fakeRuntime{containers: []*runtimeapi.Container{{Id: trainID, PodSandboxId: "sb", Labels: map[string]string{
		criPodName: "train-0", criPodNamespace: "team-a", criPodUID: "uid-0", criContainerName: "pytorch"}}}}
	var results []string
	n := &Node{Runtime: rt, IDPrefix: "containerd://", Observe: func(r string) { results = append(results, r) }}
	defer func() {
		if want := []string{LookupFound, LookupFound, LookupUnknown, LookupFailed}; !slices.Equal(results, want) {
			t.Errorf("observed %v, want %v", results, want)
		}
	}()
	pod, c, workload, ok := n.Container(trainID)
	if !ok || pod != (Pod{Namespace: "team-a", Name: "train-0", UID: "uid-0"}) ||
		c != (Container{Name: "pytorch", ID: "containerd://" + trainID}) || workload != "train" {
		t.Errorf("%+v %+v %q %v", pod, c, workload, ok)
	}
	rt.sandboxErr = errors.New("gone")
	if _, _, workload, ok = n.Container(trainID); !ok || workload != "" {
		t.Errorf("a sandbox that cannot be read: %q %v", workload, ok)
	}
	if _, _, _, ok = n.Container(sidecarID); ok {
		t.Error("a container the runtime does not list")
	}
	rt.listErr = errors.New("down")
	if _, _, _, ok = n.Container(trainID); ok {
		t.Error("a runtime that fails")
	}
	if _, _, _, ok = (&Node{}).Container(trainID); ok {
		t.Error("no runtime")
	}
}

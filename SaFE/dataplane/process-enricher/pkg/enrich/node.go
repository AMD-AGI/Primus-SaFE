/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package enrich

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Labels the kubelet sets on every container.
const (
	criPodName       = "io.kubernetes.pod.name"
	criPodNamespace  = "io.kubernetes.pod.namespace"
	criPodUID        = "io.kubernetes.pod.uid"
	criContainerName = "io.kubernetes.container.name"
	workloadIDLabel  = "primus-safe.workload.id"
)

// Results of asking the runtime for a container.
const (
	LookupFound   = "found"
	LookupUnknown = "unknown"
	LookupFailed  = "failed"
)

// clockTicks is USER_HZ, the unit of a task's start in /proc/<tid>/stat: 100 on every architecture Kubernetes runs on.
const clockTicks = 100

var (
	// containerIDRe finds the container ids in a cgroup path: every runtime names a container's cgroup after its
	// 64-hex id (cri-containerd-<id>.scope, crio-<id>.scope, .../pod<uid>/<id>).
	containerIDRe = regexp.MustCompile(`[0-9a-f]{64}`)
	// podUIDRe finds the pod in a cgroup path, written with dashes or, by the systemd driver, with underscores.
	podUIDRe = regexp.MustCompile(`pod([0-9a-f]{8}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{4}[-_][0-9a-f]{12})`)
)

// Node finds tasks in the node's /proc and containers through the container runtime.
type Node struct {
	// ProcRoot is the node's /proc as mounted.
	ProcRoot string
	// Runtime is the container runtime's CRI service; nil leaves the containers no record named unknown.
	Runtime runtimeapi.RuntimeServiceClient
	// IDPrefix is written before a container id the runtime gives, as Tetragon writes them (containerd://).
	IDPrefix string
	Timeout  time.Duration
	// Observe, when set, is given the result of each question to the runtime: LookupFound, LookupUnknown or
	// LookupFailed.
	Observe func(result string)
}

// Task reads the task tid. A task that is gone, or a zombie no longer in any container's cgroup, is not found.
func (n *Node) Task(tid int64) (Task, bool) {
	dir := filepath.Join(n.ProcRoot, strconv.FormatInt(tid, 10))
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return Task{}, false
	}
	cgroup, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil {
		return Task{}, false
	}
	t := Task{PID: tid, Started: n.started(dir)}
	zombie := false
	sc := bufio.NewScanner(bytes.NewReader(status))
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Tgid":
			if pid, err := strconv.ParseInt(value, 10, 64); err == nil && pid > 0 {
				t.PID = pid
			}
		case "State":
			zombie = strings.HasPrefix(value, "Z")
		}
	}
	// cgroup v1 repeats the path once per controller.
	seen := map[string]bool{}
	for _, id := range containerIDRe.FindAllString(string(cgroup), -1) {
		if !seen[id] {
			seen[id] = true
			t.ContainerIDs = append(t.ContainerIDs, id)
		}
	}
	if m := podUIDRe.FindStringSubmatch(string(cgroup)); m != nil {
		t.PodUID = strings.ReplaceAll(m[1], "_", "-")
	}
	if zombie && len(t.ContainerIDs) == 0 {
		return Task{}, false
	}
	return t, true
}

// started is when the task of dir started: the boot time of the node's /proc/stat and the start after boot of the
// task's stat, its 22nd field. Zero when either is not read.
func (n *Node) started(dir string) time.Time {
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return time.Time{}
	}
	// The fields after the command, which may hold spaces and parentheses, start with the 3rd.
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return time.Time{}
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return time.Time{}
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return time.Time{}
	}
	boot := n.bootTime()
	if boot.IsZero() {
		return time.Time{}
	}
	return boot.Add(time.Duration(ticks) * (time.Second / clockTicks))
}

// bootTime is the node's boot time, the btime of its /proc/stat; zero when it is not read.
func (n *Node) bootTime() time.Time {
	raw, err := os.ReadFile(filepath.Join(n.ProcRoot, "stat"))
	if err != nil {
		return time.Time{}
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if value, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			if s, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				return time.Unix(s, 0)
			}
		}
	}
	return time.Time{}
}

// Container asks the runtime for a container's pod, and the pod's labels for its workload id. A failed call is
// logged.
func (n *Node) Container(id string) (Pod, Container, string, bool) {
	if n.Runtime == nil {
		return Pod{}, Container{}, "", false
	}
	timeout := n.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := n.Runtime.ListContainers(ctx, &runtimeapi.ListContainersRequest{Filter: &runtimeapi.ContainerFilter{Id: id}})
	if err != nil {
		slog.Warn("ask the container runtime for a container", "container", id, "error", err)
		n.observe(LookupFailed)
		return Pod{}, Container{}, "", false
	}
	if len(resp.GetContainers()) == 0 {
		n.observe(LookupUnknown)
		return Pod{}, Container{}, "", false
	}
	n.observe(LookupFound)
	c := resp.GetContainers()[0]
	labels := c.GetLabels()
	pod := Pod{Namespace: labels[criPodNamespace], Name: labels[criPodName], UID: labels[criPodUID]}
	container := Container{Name: labels[criContainerName], ID: n.IDPrefix + c.GetId()}
	workload := ""
	if sandbox, err := n.Runtime.PodSandboxStatus(ctx, &runtimeapi.PodSandboxStatusRequest{PodSandboxId: c.GetPodSandboxId()}); err == nil {
		workload = sandbox.GetStatus().GetLabels()[workloadIDLabel]
	}
	return pod, container, workload, true
}

// observe passes a lookup's result to Observe.
func (n *Node) observe(result string) {
	if n.Observe != nil {
		n.Observe(result)
	}
}

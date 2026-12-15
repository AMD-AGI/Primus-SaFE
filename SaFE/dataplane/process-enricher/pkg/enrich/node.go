/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package enrich

import (
	"bufio"
	"bytes"
	"context"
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
	t := Task{PID: tid}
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

// Container asks the runtime for a container's pod, and the pod's labels for its workload id.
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
	if err != nil || len(resp.GetContainers()) == 0 {
		return Pod{}, Container{}, "", false
	}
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpumem

import (
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const gib = 1 << 30

// The fixture node (testdata/node) has four GPUs: 0000:05:00.0, 0000:15:00.0 split into two partitions (gpu_id
// 23456 and 34567), 0002:01:01.0, and a GPU node whose properties have no location_id. Container A runs four GPU
// processes on 0000:05:00.0 and opens 0000:15:00.0 without allocating; container B (a Ray head) holds 100 GiB and
// 17 GiB on the two partitions of 0000:15:00.0. A host process and a process of a container the runtime does not list
// hold memory too; pid 5001 has exited, 6001 is on an unknown gpu_id and 7001's value is not a number.
var (
	fixtureKFD  = filepath.Join("testdata", "node", "sys", "class", "kfd", "kfd")
	fixtureProc = filepath.Join("testdata", "node", "proc")

	ctrA = strings.Repeat("a", 64)
	ctrB = strings.Repeat("b", 64)
	ctrC = strings.Repeat("c", 64)

	podA = Container{PodUID: "0f3c2d1e-1111-2222-3333-444455556666", Namespace: "team-a", Pod: "train-0", Name: "trainer"}
	podB = Container{PodUID: "7d1e0000-aaaa-bbbb-cccc-ddddeeeeffff", Namespace: "team-b", Pod: "ray-head-0", Name: "ray-head"}
)

func fixtureContainers() (map[string]Container, error) {
	return map[string]Container{ctrA: podA, ctrB: podB}, nil
}

func TestReadTopologyMapsGPUIDsToPCIeAddresses(t *testing.T) {
	got, err := ReadTopology(fixtureKFD)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"12345": "0000:05:00.0",
		"23456": "0000:15:00.0",
		"34567": "0000:15:00.0",
		"45678": "0002:01:01.0",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("topology = %v, want %v", got, want)
	}
	if _, err := ReadTopology(t.TempDir()); err == nil {
		t.Error("a node without KFD has a topology")
	}
}

func TestReadProcessesSumsPartitionsAndSkipsWhatItCannotRead(t *testing.T) {
	topo, err := ReadTopology(fixtureKFD)
	if err != nil {
		t.Fatal(err)
	}
	procs, err := ReadProcesses(fixtureKFD, topo)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]map[string]uint64{}
	for _, p := range procs {
		got[p.PID] = p.VRAM
	}
	want := map[int64]map[string]uint64{
		1001: {"0000:05:00.0": 17 * gib, "0000:15:00.0": 0},
		1002: {"0000:05:00.0": 1 * gib},
		1003: {"0000:05:00.0": 2 * gib},
		1004: {"0000:05:00.0": gib / 2},
		2001: {"0000:15:00.0": 117 * gib},
		3001: {"0000:05:00.0": 64 << 20},
		4001: {"0002:01:01.0": 1 << 20},
		5001: {"0000:05:00.0": 999},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("processes = %v, want %v", got, want)
	}
	if _, err := ReadProcesses(t.TempDir(), topo); err == nil {
		t.Error("a node without KFD has processes")
	}
}

func TestReadProcInfo(t *testing.T) {
	for _, tc := range []struct {
		pid  int64
		want ProcInfo
	}{
		{1001, ProcInfo{ContainerID: ctrA, ContainerPID: 7, Binary: "python3"}},         // cgroup v2, systemd driver
		{2001, ProcInfo{ContainerID: ctrB, ContainerPID: 1, Binary: "ray::Trainer"}},    // cgroup v1, cgroupfs driver
		{3001, ProcInfo{ContainerID: "", ContainerPID: 3001, Binary: "gpu-burn"}},       // host process
		{1003, ProcInfo{ContainerID: ctrA, ContainerPID: 9, Binary: "VLLM::EngineCor"}}, // 15-byte comm
		{4001, ProcInfo{ContainerID: ctrC, ContainerPID: 3, Binary: "orphan"}},          // container not listed
	} {
		got, err := ReadProcInfo(fixtureProc, tc.pid)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ReadProcInfo(%d) = %+v, %v; want %+v", tc.pid, got, err, tc.want)
		}
	}
	if _, err := ReadProcInfo(fixtureProc, 5001); err == nil {
		t.Error("an exited process has info")
	}
}

func TestReadProcInfoWithoutNSpidKeepsTheHostPid(t *testing.T) {
	proc := t.TempDir()
	writeFile(t, filepath.Join(proc, "42", "cgroup"), "0::/docker/"+ctrA+"\n")
	writeFile(t, filepath.Join(proc, "42", "status"), "Name:\tpython\nPid:\t42\n")
	got, err := ReadProcInfo(proc, 42)
	if err != nil || !reflect.DeepEqual(got, ProcInfo{ContainerID: ctrA, ContainerPID: 42, Binary: "python"}) {
		t.Errorf("ReadProcInfo = %+v, %v", got, err)
	}
}

// On a node that is itself a container (kind, docker-in-docker) the cgroup path holds the node's id before the
// container's, and in a pod that runs its own containers the pod container's before one the node's runtime does not
// know. The process goes to the innermost id the runtime lists, whichever position it has.
func TestANestedCgroupPathGoesToTheContainerTheRuntimeLists(t *testing.T) {
	node := strings.Repeat("d", 64)
	inner := strings.Repeat("e", 64)
	proc := t.TempDir()
	// kind: the node container, then the pod's container; cgroup v1 repeats the path per controller.
	kind := "/system.slice/docker-" + node + ".scope/kubelet.slice/kubelet-kubepods.slice/kubepods-pod0f3c.slice/cri-containerd-" + ctrA + ".scope"
	writeFile(t, filepath.Join(proc, "10", "cgroup"), "12:memory:"+kind+"\n11:cpu:"+kind+"\n0::"+kind+"\n")
	writeFile(t, filepath.Join(proc, "10", "status"), "Name:\tpython\nNSpid:\t10\t5\n")
	// A GPU pod running docker inside: the pod's container, then the inner one.
	writeFile(t, filepath.Join(proc, "20", "cgroup"), "0::/kubepods/pod7d1e/"+ctrB+"/docker/"+inner+"\n")
	writeFile(t, filepath.Join(proc, "20", "status"), "Name:\tpython\nNSpid:\t20\t9\t1\n")

	kindInfo, err := ReadProcInfo(proc, 10)
	if err != nil || !reflect.DeepEqual(kindInfo, ProcInfo{ContainerID: node, Nested: []string{node, ctrA}, ContainerPID: 5, Binary: "python"}) {
		t.Fatalf("kind: %+v, %v", kindInfo, err)
	}
	dindInfo, err := ReadProcInfo(proc, 20)
	if err != nil || !reflect.DeepEqual(dindInfo, ProcInfo{ContainerID: ctrB, Nested: []string{ctrB, inner}, ContainerPID: 1, Binary: "python"}) {
		t.Fatalf("docker in a pod: %+v, %v", dindInfo, err)
	}

	containers, _ := fixtureContainers()
	snap := Aggregate([]Sample{
		{Process: Process{PID: 10, VRAM: map[string]uint64{"0000:05:00.0": 3 * gib}}, Info: kindInfo},
		{Process: Process{PID: 20, VRAM: map[string]uint64{"0000:15:00.0": 5 * gib}}, Info: dindInfo},
		{Process: Process{PID: 30, VRAM: map[string]uint64{"0000:15:00.0": gib}}, Info: ProcInfo{ContainerID: node, Nested: []string{node, inner}}},
	}, containers, 0)
	got := map[string]uint64{}
	for _, u := range snap.Containers {
		got[u.Container.Pod+"@"+u.Address] = u.Bytes
	}
	if want := map[string]uint64{"train-0@0000:05:00.0": 3 * gib, "ray-head-0@0000:15:00.0": 5 * gib}; !reflect.DeepEqual(got, want) {
		t.Errorf("usage = %v, want %v", got, want)
	}
	if snap.Unattributed["0000:15:00.0"] != gib {
		t.Errorf("a path with no listed id is unattributed: %v", snap.Unattributed)
	}
}

func TestBoundLabelKeepsBinaryShortAndValid(t *testing.T) {
	for in, want := range map[string]string{
		"python3":                     "python3",
		"bad\xffname":                 "bad?name",
		strings.Repeat("x", 100):      strings.Repeat("x", maxBinaryLen),
		strings.Repeat("é", 20):       strings.Repeat("é", maxBinaryLen/2),
		"a" + strings.Repeat("é", 20): "a" + strings.Repeat("é", (maxBinaryLen-1)/2),
	} {
		got := boundLabel(in)
		if got != want || len(got) > maxBinaryLen {
			t.Errorf("boundLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCollectAggregatesTheFixtureNode(t *testing.T) {
	snap, err := Collect(fixtureKFD, fixtureProc, fixtureContainers, DefaultMaxContainers)
	if err != nil {
		t.Fatal(err)
	}
	want := Snapshot{
		Containers: []ContainerUsage{
			{Address: "0000:15:00.0", Container: podB, Bytes: 117 * gib, Top: []ProcessUsage{{1, "ray::Trainer", 117 * gib}}},
			{Address: "0000:05:00.0", Container: podA, Bytes: 17*gib + gib + 2*gib + gib/2, Top: []ProcessUsage{
				{7, "python3", 17 * gib}, {9, "VLLM::EngineCor", 2 * gib}, {8, "python3", 1 * gib},
			}},
			{Address: "0000:15:00.0", Container: podA, Bytes: 0, Top: []ProcessUsage{}},
		},
		Unattributed: map[string]uint64{"0000:05:00.0": 64 << 20, "0002:01:01.0": 1 << 20},
	}
	if !reflect.DeepEqual(snap, want) {
		t.Errorf("snapshot =\n%+v\nwant\n%+v", snap, want)
	}
}

func TestCollectFailsWithoutWhatItNeeds(t *testing.T) {
	if _, err := Collect(t.TempDir(), fixtureProc, fixtureContainers, 0); err == nil {
		t.Error("collected without KFD")
	}
	if _, err := Collect(fixtureKFD, t.TempDir(), fixtureContainers, 0); !errors.Is(err, errNoHostProcesses) {
		t.Errorf("collected with a proc root that is not the host's: %v", err)
	}
	failing := func() (map[string]Container, error) { return nil, errors.New("runtime down") }
	if _, err := Collect(fixtureKFD, fixtureProc, failing, 0); err == nil || !strings.Contains(err.Error(), "runtime down") {
		t.Errorf("collected without the container list: %v", err)
	}

	// A GPU node with no process on its GPUs is a success with nothing to export.
	kfd := t.TempDir()
	writeFile(t, filepath.Join(kfd, "topology", "nodes", "1", "gpu_id"), "12345\n")
	writeFile(t, filepath.Join(kfd, "topology", "nodes", "1", "properties"), "location_id 1280\ndomain 0\n")
	if err := os.MkdirAll(filepath.Join(kfd, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	snap, err := Collect(kfd, t.TempDir(), fixtureContainers, 0)
	if err != nil || len(snap.Containers) != 0 || len(snap.Unattributed) != 0 {
		t.Errorf("idle node = %+v, %v", snap, err)
	}
}

func TestAggregateKeepsTheTopThreeProcesses(t *testing.T) {
	const addr = "0000:05:00.0"
	var samples []Sample
	// Ten processes, 1..10 GiB, two of them tied at 5 GiB, and one holding nothing.
	for i, size := range []uint64{1, 2, 3, 4, 5, 5, 7, 8, 9, 10, 0} {
		pid := int64(100 + i)
		samples = append(samples, Sample{
			Process: Process{PID: pid, VRAM: map[string]uint64{addr: size * gib}},
			Info:    ProcInfo{ContainerID: ctrA, ContainerPID: pid - 99, Binary: fmt.Sprintf("worker%d", i)},
		})
	}
	snap := Aggregate(samples, map[string]Container{ctrA: podA}, 0)
	if len(snap.Containers) != 1 {
		t.Fatalf("containers = %+v", snap.Containers)
	}
	c := snap.Containers[0]
	if c.Bytes != 54*gib {
		t.Errorf("container bytes = %d, want 54 GiB", c.Bytes)
	}
	want := []ProcessUsage{{10, "worker9", 10 * gib}, {9, "worker8", 9 * gib}, {8, "worker7", 8 * gib}}
	if !reflect.DeepEqual(c.Top, want) {
		t.Errorf("top = %+v, want %+v", c.Top, want)
	}

	// Ties are broken by the in-container pid, so the series do not flap between scrapes.
	tied := Aggregate(samples[3:6], map[string]Container{ctrA: podA}, 0).Containers[0].Top
	if got := []int64{tied[0].ContainerPID, tied[1].ContainerPID, tied[2].ContainerPID}; !reflect.DeepEqual(got, []int64{5, 6, 4}) {
		t.Errorf("tied order = %v, want [5 6 4]", got)
	}
}

func TestAggregateSumsARestartedContainerIntoOneSeries(t *testing.T) {
	const addr = "0000:05:00.0"
	oldID, newID := strings.Repeat("d", 64), strings.Repeat("e", 64)
	samples := []Sample{
		// The old instance's pid 1 is stuck holding memory while the new instance's pid 1 runs.
		{Process{PID: 500, VRAM: map[string]uint64{addr: 4 * gib}}, ProcInfo{ContainerID: oldID, ContainerPID: 1, Binary: "python3"}},
		{Process{PID: 600, VRAM: map[string]uint64{addr: 6 * gib}}, ProcInfo{ContainerID: newID, ContainerPID: 1, Binary: "python3"}},
		{Process{PID: 601, VRAM: map[string]uint64{addr: 1 * gib}}, ProcInfo{ContainerID: newID, ContainerPID: 2, Binary: "python3"}},
	}
	snap := Aggregate(samples, map[string]Container{oldID: podA, newID: podA}, 0)
	if len(snap.Containers) != 1 {
		t.Fatalf("containers = %+v, want one series for the two instances", snap.Containers)
	}
	c := snap.Containers[0]
	want := []ProcessUsage{{1, "python3", 10 * gib}, {2, "python3", 1 * gib}}
	if c.Bytes != 11*gib || !reflect.DeepEqual(c.Top, want) {
		t.Errorf("container = %+v", c)
	}
}

func TestAggregateBoundsTheSeriesOfANode(t *testing.T) {
	containers := map[string]Container{}
	var samples []Sample
	// 40 containers with 5 processes each on 8 GPUs.
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("%064x", i+1)
		containers[id] = Container{PodUID: fmt.Sprintf("pod-%02d", i), Namespace: "ns", Pod: fmt.Sprintf("p-%02d", i), Name: "main"}
		for j := 0; j < 5; j++ {
			vram := map[string]uint64{}
			for g := 0; g < 8; g++ {
				vram[fmt.Sprintf("0000:%02x:00.0", g+1)] = uint64(i*100+j+1) << 20
			}
			samples = append(samples, Sample{
				Process: Process{PID: int64(i*10 + j + 1), VRAM: vram},
				Info:    ProcInfo{ContainerID: id, ContainerPID: int64(j + 1), Binary: "python3"},
			})
		}
	}
	snap := Aggregate(samples, containers, 100)
	if len(snap.Containers) != 100 || snap.Dropped != 40*8-100 {
		t.Fatalf("containers = %d, dropped = %d; want 100 and 220", len(snap.Containers), snap.Dropped)
	}
	for _, c := range snap.Containers {
		if len(c.Top) > TopProcesses {
			t.Fatalf("%s has %d process series", c.Container.Pod, len(c.Top))
		}
		// The containers holding the most are the ones kept: 12 whole containers and 4 GPUs of the 13th.
		if c.Container.PodUID < "pod-27" {
			t.Errorf("kept %s while larger containers were dropped", c.Container.PodUID)
		}
	}

	reg := prometheus.NewRegistry()
	store := NewStore("node-a")
	store.Set(snap)
	reg.MustRegister(store)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := 0
	for _, f := range families {
		series += len(f.GetMetric())
	}
	// 100 container series, 300 process series, the success and dropped gauges.
	if series != 402 {
		t.Errorf("series = %d, want 402", series)
	}
}

func TestStoreExportsTheSnapshot(t *testing.T) {
	snap, err := Collect(fixtureKFD, fixtureProc, fixtureContainers, DefaultMaxContainers)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore("node-a")
	reg := prometheus.NewRegistry()
	reg.MustRegister(store)

	if got := scrape(t, reg); !strings.Contains(got, `device_exporter_gpu_vram_collect_success{node="node-a"} 0`) ||
		strings.Contains(got, "gpu_container_vram_bytes{") {
		t.Errorf("before the first collection:\n%s", got)
	}

	store.Set(snap)
	got := scrape(t, reg)
	for _, line := range []string{
		`device_exporter_gpu_vram_collect_success{node="node-a"} 1`,
		`device_exporter_gpu_vram_dropped_containers{node="node-a"} 0`,
		`gpu_container_vram_bytes{address="0000:15:00.0",container="ray-head",namespace="team-b",node="node-a",pod="ray-head-0",pod_uid="7d1e0000-aaaa-bbbb-cccc-ddddeeeeffff"} 1.25627793408e+11`,
		`gpu_container_vram_bytes{address="0000:15:00.0",container="trainer",namespace="team-a",node="node-a",pod="train-0",pod_uid="0f3c2d1e-1111-2222-3333-444455556666"} 0`,
		`gpu_process_vram_bytes{address="0000:05:00.0",binary="VLLM::EngineCor",container="trainer",container_pid="9",namespace="team-a",node="node-a",pod="train-0",pod_uid="0f3c2d1e-1111-2222-3333-444455556666"} 2.147483648e+09`,
		`gpu_process_vram_bytes{address="0000:15:00.0",binary="ray::Trainer",container="ray-head",container_pid="1",namespace="team-b",node="node-a",pod="ray-head-0",pod_uid="7d1e0000-aaaa-bbbb-cccc-ddddeeeeffff"} 1.25627793408e+11`,
		`gpu_unattributed_vram_bytes{address="0002:01:01.0",node="node-a"} 1.048576e+06`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %s in:\n%s", line, got)
		}
	}
	if n := strings.Count(got, "\ngpu_process_vram_bytes{"); n != 4 {
		t.Errorf("process series = %d, want 4 (3 for trainer on 0000:05:00.0, 1 for ray-head)", n)
	}
	if strings.Contains(got, `container_pid="10"`) {
		t.Error("the fourth process of trainer is exported")
	}

	store.Fail()
	if got := scrape(t, reg); strings.Contains(got, "gpu_container_vram_bytes{") || strings.Contains(got, "gpu_unattributed_vram_bytes{") {
		t.Errorf("a failed collection still exports the last snapshot:\n%s", got)
	}
}

func TestStoreSkipsInvalidLabelValues(t *testing.T) {
	store := NewStore("node-a")
	store.Set(Snapshot{Containers: []ContainerUsage{
		{Address: "0000:05:00.0", Container: Container{PodUID: "u", Namespace: "n", Pod: "p\xff", Name: "c"}, Bytes: 1},
		{Address: "0000:05:00.0", Container: Container{PodUID: "u2", Namespace: "n", Pod: "p", Name: "c"}, Bytes: 2},
	}})
	reg := prometheus.NewRegistry()
	reg.MustRegister(store)
	got := scrape(t, reg)
	if strings.Count(got, "\ngpu_container_vram_bytes{") != 1 || !strings.Contains(got, `pod_uid="u2"`) {
		t.Errorf("scrape:\n%s", got)
	}
}

// scrape serves reg the way the exporter does and returns the text exposition, with its series sorted.
func scrape(t *testing.T, reg *prometheus.Registry) string {
	t.Helper()
	srv := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError}))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	sort.Strings(lines)
	return "\n" + strings.Join(lines, "\n") + "\n"
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

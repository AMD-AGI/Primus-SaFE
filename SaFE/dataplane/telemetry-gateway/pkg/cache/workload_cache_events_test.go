/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"bytes"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newEventCache() *WorkloadCache {
	c := NewWorkloadCache(nil, time.Hour)
	// Tests rebuild by hand; a long delay keeps the background rebuild out of the way.
	c.rebuildDelay = time.Hour
	return c
}

// A Pod event indexes the pod by uid, name and node, and joins it to the
// device bindings already loaded, without reading the database.
func TestSetPodIndexesThePodAndItsDevices(t *testing.T) {
	c := newEventCache()
	c.src.devices = []deviceRow{{podUID: "pod-1", node: "node-a", address: "0000:01:00.0"}}
	info := NewWorkloadInfo(WorkloadInfo{WorkloadUID: "wl-1", WorkloadName: "train"}, "pj-1")
	c.SetPod("pod-1", "train-0", "node-a", info)
	c.rebuildMaps()

	if c.LookupByPodUID("pod-1") != info || c.LookupByPodName("train-0") != info ||
		c.LookupByAddress("node-a", "0000:01:00.0") != info || len(c.LookupByNode("node-a")) != 1 {
		t.Fatal("the event did not index the pod")
	}
	if s := c.Stats(); s["pod_uid_workload"] != 1 || s["address_workload"] != 1 || s["job_workload"] != 0 {
		t.Errorf("stats = %v", s)
	}

	c.SetPod("pod-1", "train-0", "node-a", nil)
	c.rebuildMaps()
	if c.LookupByPodUID("pod-1") != nil || c.LookupByAddress("node-a", "0000:01:00.0") != nil || c.LookupByPodName("train-0") != nil {
		t.Error("an ended pod is still indexed")
	}
	c.SetPod("", "x", "node-a", info)
	if len(c.src.events) != 1 {
		t.Error("a pod without a uid was recorded")
	}
}

// What a Pod event says wins over the database's row for the pod, and an
// ended pod stays out of the index while the database still lists it as live.
func TestPodEventsWinOverTheDatabase(t *testing.T) {
	c := newEventCache()
	fromDB := &WorkloadInfo{WorkloadUID: "wl-1", Type: "Workload"}
	c.src.dbPods = map[string]podEntry{
		"pod-1": {name: "train-0", nodes: []string{"node-a"}, info: fromDB},
		"pod-2": {name: "train-1", nodes: []string{"node-a"}, info: fromDB},
	}
	fromPod := &WorkloadInfo{WorkloadUID: "wl-1", Type: "PyTorchJob"}
	c.SetPod("pod-1", "train-0", "node-a", fromPod)
	c.SetPod("pod-2", "train-1", "node-a", nil)
	c.rebuildMaps()
	if c.LookupByPodUID("pod-1") != fromPod || c.LookupByPodName("train-0") != fromPod {
		t.Error("the database row beat the Pod event")
	}
	if c.LookupByPodUID("pod-2") != nil {
		t.Error("the database brought back a pod whose event ended it")
	}
	if got := len(c.LookupByNode("node-a")); got != 1 {
		t.Errorf("node-a has %d workloads, want 1", got)
	}
}

func TestEndedPodsAreForgottenOnceTheDatabaseAgrees(t *testing.T) {
	before := time.Now()
	s := sources{
		dbPods: map[string]podEntry{"still-live": {info: &WorkloadInfo{}}},
		events: map[string]podEvent{
			"still-live": {at: before.Add(-time.Minute)},
			"closed":     {at: before.Add(-time.Minute)},
			"after-read": {at: before.Add(time.Minute)},
			"running":    {podEntry: podEntry{info: &WorkloadInfo{}}, at: before.Add(-time.Minute)},
		},
	}
	s.forgetEndedPods(before)
	for uid, keep := range map[string]bool{"still-live": true, "closed": false, "after-read": true, "running": true} {
		if _, ok := s.events[uid]; ok != keep {
			t.Errorf("%s kept = %v, want %v", uid, ok, keep)
		}
	}
}

// A VK Pod's GPU is attributed by the Autopilot binding, which names the
// physical host and the pod: a pod indexed by its event resolves it, with
// every ancestor of the pod, ahead of the bound workload alone.
func TestABindingResolvesThroughAPodIndexedByItsEvent(t *testing.T) {
	c := newEventCache()
	c.bindings = []*bindingSource{newBindingSource(BindingConfig{QueryURL: "http://vmselect/api/v1/query"})}
	c.src.gpuIndex = map[string]string{AddressKey("host-1", "0000:01:00.0"): "0"}
	c.src.bindings = []gpuBinding{{node: "host-1", index: "0", podUID: "vk-pod", workloadUID: "wl-1"}}
	c.src.bindingWorkloads = map[string]*WorkloadInfo{"wl-1": {WorkloadUID: "wl-1"}}
	c.rebuildMaps()
	if got := c.LookupByNodeDevice("host-1", "0"); got != c.src.bindingWorkloads["wl-1"] {
		t.Fatalf("before the pod event the binding resolves to %+v, want the bound workload", got)
	}

	pod := NewWorkloadInfo(WorkloadInfo{WorkloadUID: "wl-1", WorkloadName: "train"}, "sandbox-1")
	c.SetPod("vk-pod", "train-0", "vk-node-a", pod)
	c.rebuildMaps()
	if c.LookupByNodeDevice("host-1", "0") != pod || c.LookupByAddress("host-1", "0000:01:00.0") != pod {
		t.Error("the binding did not resolve through the pod")
	}
	if BindingEntries() != 1 {
		t.Errorf("binding entries = %d", BindingEntries())
	}
}

// Two Slurm jobs on a node leave a container without a job id unattributed,
// and the node is counted.
func TestAmbiguousNodesAreCounted(t *testing.T) {
	c := newEventCache()
	a := &WorkloadInfo{WorkloadUID: "slurm:1", InfraType: "slurm"}
	b := &WorkloadInfo{WorkloadUID: "slurm:2", InfraType: "slurm"}
	c.src.slurm = slurmSource{
		jobMap:    map[string]*WorkloadInfo{"1": a, "2": b},
		nodeMap:   map[string][]*WorkloadInfo{"node-c": {a, b}, "node-d": {a}},
		deviceMap: map[string]*WorkloadInfo{"node-c:0": a},
	}
	c.src.containers = []containerRow{
		{node: "node-c", addresses: []string{"gpu-c0"}},
		{node: "node-c", jobID: "2", addresses: []string{"gpu-c1"}},
		{node: "node-d", addresses: []string{"gpu-d0"}},
	}
	c.rebuildMaps()
	if c.LookupByAddress("node-c", "gpu-c0") != nil || c.LookupByAddress("node-c", "gpu-c1") != b || c.LookupByAddress("node-d", "gpu-d0") != a {
		t.Error("container attribution")
	}
	if c.LookupByNodeDevice("node-c", "0") != nil {
		t.Error("the positional guess survived container data")
	}
	if s := c.Stats(); s["ambiguous_nodes"] != 1 || s["job_workload"] != 2 {
		t.Errorf("stats = %v", s)
	}
	var buf bytes.Buffer
	c.WriteCacheMetrics(&buf)
	if !strings.Contains(buf.String(), "\ntelemetry_gateway_workload_ambiguous_nodes 1\n") {
		t.Errorf("metrics:\n%s", buf.String())
	}
}

// Pod events, rebuilds and lookups run at once; a reader keeps reading the
// ancestors of what it looked up while events replace it. Run with -race.
func TestEventsRebuildsAndLookupsRunConcurrently(t *testing.T) {
	c := NewWorkloadCache(nil, time.Hour)
	c.rebuildDelay = time.Millisecond
	c.src.devices = []deviceRow{{podUID: "pod-0", node: "node-a", address: "gpu-0"}}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				uid := "pod-" + strconv.Itoa(i%8)
				c.SetPod(uid, uid, "node-a", NewWorkloadInfo(WorkloadInfo{WorkloadUID: "wl"}, "a-"+strconv.Itoa(w), "b"))
				if i%5 == 0 {
					c.rebuildMaps()
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, info := range []*WorkloadInfo{c.LookupByPodUID("pod-0"), c.LookupByAddress("node-a", "gpu-0"), c.LookupByPodName("pod-3")} {
					if info != nil {
						_ = len(info.AncestorUIDs)
						for _, a := range info.AncestorUIDs {
							_ = a
						}
					}
				}
				_ = c.LookupByNode("node-a")
				_ = c.Stats()
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
	c.rebuildMaps()
	if c.LookupByPodUID("pod-0") == nil {
		t.Error("pod-0 is not indexed")
	}
}

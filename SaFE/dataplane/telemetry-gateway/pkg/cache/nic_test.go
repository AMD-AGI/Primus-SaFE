/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// nicVector is autopilot_nic_pod_binding as the virtual kubelet serves it: its
// own pod is in pod, the bound one in exported_pod and pod_uuid.
const nicVector = `{"status":"success","data":{"resultType":"vector","result":[
	{"metric":{"__name__":"autopilot_nic_pod_binding","binding":"host","hostname":"h1","node":"vk-h1","nic_bdf":"0002:00:09.0","rdma_device":"ionic_0","netdev":"enP2p0s9","gpu_bdf":"","pod":"autopilot-vk-1","exported_pod":"train-0","pod_uuid":"p1"},"value":[1700000000,"1"]},
	{"metric":{"binding":"host","hostname":"h1","nic_bdf":"0002:00:09.0","pod_uuid":"p2"},"value":[1700000000,"1"]},
	{"metric":{"binding":"host","hostname":"h1","nic_bdf":"0002:00:0a.0","pod_uuid":"p1"},"value":[1700000000,"0"]},
	{"metric":{"binding":"host","hostname":"h1","rdma_device":"ionic_2","pod_uuid":"p1"},"value":[1700000000,"1"]}
]}}`

func nicServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("query"); got != DefaultNICBindingMetric {
			t.Errorf("query = %q", got)
		}
		w.WriteHeader(status)
		w.Write([]byte(nicVector))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// uidsOf are the uids a NIC is attributed to, in order, a shared one with a *.
func uidsOf(holders []NICHolder) string {
	var uids []string
	for _, h := range holders {
		uid := h.Info.WorkloadUID
		if h.Shared {
			uid += "*"
		}
		uids = append(uids, uid)
	}
	return strings.Join(uids, ",")
}

// bindNIC binds the NIC at one address of h1 to pods, in order.
func bindNIC(pods ...string) []gpuBinding {
	var out []gpuBinding
	for _, p := range pods {
		out = append(out, gpuBinding{node: "h1", address: "0002:00:09.0", podUID: p})
	}
	return out
}

// A uid is attributed the NIC once, and shares it when a pod that is not under
// it holds the NIC too.
func TestNICHoldersAreSharedOnlyWithPodsOutsideTheUID(t *testing.T) {
	a, b := &WorkloadInfo{WorkloadUID: "a"}, &WorkloadInfo{WorkloadUID: "b"}
	byPod := map[string]*WorkloadInfo{"a-0": a, "a-1": a, "b-0": b,
		"job-0": NewWorkloadInfo(WorkloadInfo{WorkloadUID: "safe"}, "pj"),
		"old-0": NewWorkloadInfo(WorkloadInfo{WorkloadUID: "dep"}, "rs-1"),
		"new-0": NewWorkloadInfo(WorkloadInfo{WorkloadUID: "dep"}, "rs-2")}
	for name, tc := range map[string]struct {
		pods []string
		uids string
	}{
		"one pod":                               {[]string{"a-0"}, "a"},
		"two containers of one pod":             {[]string{"a-0", "a-0"}, "a"},
		"two pods of one workload":              {[]string{"a-0", "a-1"}, "a"},
		"two workloads":                         {[]string{"b-0", "a-0"}, "a*,b*"},
		"a workload and a pod of no other":      {[]string{"a-0", "stranger"}, "a*"},
		"only a pod of no workload":             {[]string{"stranger"}, ""},
		"a workload and its ancestor":           {[]string{"job-0"}, "pj,safe"},
		"an ancestor and a pod of no other":     {[]string{"job-0", "stranger"}, "pj*,safe*"},
		"one workload through two other owners": {[]string{"old-0", "new-0"}, "dep,rs-1*,rs-2*"},
	} {
		nics, _ := buildNICMap(bindNIC(tc.pods...), byPod)
		if got := uidsOf(nics[AddressKey("h1", "0002:00:09.0")]); got != tc.uids {
			t.Errorf("%s: attributed to %q, want %q", name, got, tc.uids)
		}
	}
}

// Two SaFE workloads under one parent have the root as WorkloadUID. Each keeps
// its own counters, marked shared, and the root gets one copy that is not, in
// whatever order the bindings come.
func TestTwoChildrenOfOneRootShareANIC(t *testing.T) {
	child := func(id string) *WorkloadInfo {
		return NewWorkloadInfo(WorkloadInfo{WorkloadUID: "root", WorkloadName: "sweep", WorkloadID: id, Workspace: "ws-a"}, "uid-"+id)
	}
	a, b := child("child-a"), child("child-b")
	byPod := map[string]*WorkloadInfo{"pa": a, "pb": b}
	want := []NICHolder{
		{Info: &WorkloadInfo{WorkloadUID: "root", WorkloadName: "sweep", Workspace: "ws-a"}},
		{Info: &WorkloadInfo{WorkloadUID: "uid-child-a", WorkloadName: "sweep", WorkloadID: "child-a", Workspace: "ws-a"}, Shared: true},
		{Info: &WorkloadInfo{WorkloadUID: "uid-child-b", WorkloadName: "sweep", WorkloadID: "child-b", Workspace: "ws-a"}, Shared: true},
	}
	for _, order := range [][]string{{"pa", "pb"}, {"pb", "pa"}} {
		nics, used := buildNICMap(bindNIC(order...), byPod)
		if got := nics[AddressKey("h1", "0002:00:09.0")]; !reflect.DeepEqual(got, want) {
			t.Errorf("%v: attributed to %q", order, uidsOf(got))
			for _, h := range got {
				t.Logf("  %+v shared=%v", *h.Info, h.Shared)
			}
		}
		if used != 2 {
			t.Errorf("%v: %d bindings used, want 2", order, used)
		}
	}
	// The pods' own identities are the cache's and stay as they were.
	if !reflect.DeepEqual(a, child("child-a")) || !reflect.DeepEqual(b, child("child-b")) {
		t.Errorf("the pods' workloads changed: %+v, %+v", *a, *b)
	}
}

// The bindings are read with the metric's own labels, follow the pods as they
// end, and leave the GPU attribution alone.
func TestLookupNICFollowsThePods(t *testing.T) {
	c := NewWorkloadCache(nil, time.Minute)
	c.EnableNICBindings(BindingConfig{QueryURL: nicServer(t, http.StatusOK).URL})
	c.src.nicBindings = c.loadNICBindings(context.Background())
	c.src.events["p1"] = podEvent{podEntry: podEntry{name: "train-0", info: &WorkloadInfo{WorkloadUID: "a"}}}
	c.src.events["p2"] = podEvent{podEntry: podEntry{name: "train-1", info: &WorkloadInfo{WorkloadUID: "b"}}}
	c.rebuildMaps()

	if got := c.LookupNIC("h1", "0002:00:09.0"); uidsOf(got) != "a*,b*" {
		t.Errorf("attributed to %q, want a and b, shared", uidsOf(got))
	}
	if got := c.LookupNIC("h1", "0002:00:0a.0"); len(got) != 0 {
		t.Errorf("a released NIC is held by %q", uidsOf(got))
	}
	for _, key := range [][2]string{{"h2", "0002:00:09.0"}, {"", "0002:00:09.0"}, {"h1", ""}} {
		if got := c.LookupNIC(key[0], key[1]); len(got) != 0 {
			t.Errorf("LookupNIC(%q, %q) = %q, want none", key[0], key[1], uidsOf(got))
		}
	}
	if got := c.LookupByAddress("h1", "0002:00:09.0"); got != nil {
		t.Errorf("a NIC binding attributed a GPU address to %s", got.WorkloadUID)
	}
	if got := c.Stats()["nic_workload"]; got != 1 {
		t.Errorf("nic_workload = %d, want 1", got)
	}

	c.src.nicBindings = c.src.nicBindings[:1]
	c.rebuildMaps()
	if got := c.LookupNIC("h1", "0002:00:09.0"); uidsOf(got) != "a" {
		t.Errorf("after p2 let go: attributed to %q, want a alone", uidsOf(got))
	}
}

func TestNICBindingsWithoutURLAreOff(t *testing.T) {
	c := NewWorkloadCache(nil, time.Minute)
	c.EnableNICBindings(BindingConfig{})
	if c.nicBindings != nil || c.loadNICBindings(context.Background()) != nil {
		t.Error("NIC bindings enabled without a query URL")
	}
}

// A failed NIC query is counted as one, not as a failed GPU query.
func TestNICBindingFailuresAreCountedApart(t *testing.T) {
	c := NewWorkloadCache(nil, time.Minute)
	c.EnableNICBindings(BindingConfig{QueryURL: nicServer(t, http.StatusBadGateway).URL})
	gpu, nic := BindingQueryFailures(), nicBindingQueryFailures.Load()
	if got := c.loadNICBindings(context.Background()); got != nil {
		t.Errorf("bindings = %+v, want none", got)
	}
	if BindingQueryFailures() != gpu || nicBindingQueryFailures.Load() != nic+1 {
		t.Errorf("failures: gpu +%d, nic +%d; want 0 and 1", BindingQueryFailures()-gpu, nicBindingQueryFailures.Load()-nic)
	}
	var buf bytes.Buffer
	WriteBindingMetrics(&buf)
	for _, want := range []string{"\ntelemetry_gateway_nic_binding_query_failures_total ", "\ntelemetry_gateway_nic_binding_entries "} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output lacks %q", want)
		}
	}
}

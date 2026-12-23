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

// uidsOf are the workloads of a NIC's holders, in order.
func uidsOf(h NICHolders) string {
	var uids []string
	for _, w := range h.Workloads {
		uids = append(uids, w.WorkloadUID)
	}
	return strings.Join(uids, ",")
}

func TestNICHoldersAreSharedOnlyBetweenWorkloads(t *testing.T) {
	a, b := &WorkloadInfo{WorkloadUID: "a"}, &WorkloadInfo{WorkloadUID: "b"}
	byPod := map[string]*WorkloadInfo{"a-0": a, "a-1": a, "b-0": b}
	bind := func(address string, pods ...string) []gpuBinding {
		var out []gpuBinding
		for _, p := range pods {
			out = append(out, gpuBinding{node: "h1", address: address, podUID: p})
		}
		return out
	}
	for name, tc := range map[string]struct {
		pods   []string
		uids   string
		shared bool
	}{
		"one pod":                          {[]string{"a-0"}, "a", false},
		"two pods of one workload":         {[]string{"a-0", "a-1"}, "a", false},
		"two workloads":                    {[]string{"b-0", "a-0"}, "a,b", true},
		"a workload and a pod of no other": {[]string{"a-0", "stranger"}, "a", true},
		"only a pod of no workload":        {[]string{"stranger"}, "", false},
	} {
		nics, _ := buildNICMap(bind("0002:00:09.0", tc.pods...), byPod)
		got := nics[AddressKey("h1", "0002:00:09.0")]
		if uidsOf(got) != tc.uids || got.Shared != tc.shared {
			t.Errorf("%s: held by %q, shared %v; want %q, %v", name, uidsOf(got), got.Shared, tc.uids, tc.shared)
		}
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

	if got := c.LookupNIC("h1", "0002:00:09.0"); uidsOf(got) != "a,b" || !got.Shared {
		t.Errorf("held by %q, shared %v; want a and b, shared", uidsOf(got), got.Shared)
	}
	if got := c.LookupNIC("h1", "0002:00:0a.0"); len(got.Workloads) != 0 {
		t.Errorf("a released NIC is held by %q", uidsOf(got))
	}
	for _, key := range [][2]string{{"h2", "0002:00:09.0"}, {"", "0002:00:09.0"}, {"h1", ""}} {
		if got := c.LookupNIC(key[0], key[1]); len(got.Workloads) != 0 {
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
	if got := c.LookupNIC("h1", "0002:00:09.0"); uidsOf(got) != "a" || got.Shared {
		t.Errorf("after p2 let go: held by %q, shared %v; want a alone", uidsOf(got), got.Shared)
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

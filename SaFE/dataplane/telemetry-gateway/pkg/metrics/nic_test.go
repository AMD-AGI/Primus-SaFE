/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"reflect"
	"testing"

	"github.com/prometheus/prometheus/prompb"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// nicSeries is a series of AMD's network metrics exporter as vmagent writes it.
func nicSeries(name, node, hostname, address string) prompb.TimeSeries {
	return prompb.TimeSeries{
		Labels: []prompb.Label{
			{Name: "__name__", Value: name},
			{Name: "node", Value: node},
			{Name: "hostname", Value: hostname},
			{Name: "pcie_bus_id", Value: address},
			{Name: "rdma_dev_name", Value: "ionic_0"},
		},
		Samples: []prompb.Sample{{Value: 7, Timestamp: 1}},
	}
}

func nicHandler(holders cache.NICHolders) *Handler {
	return NewHandler(stubLookup{nics: map[string]cache.NICHolders{cache.AddressKey("h1", "0002:00:09.0"): holders}}, Options{})
}

func TestRDMACountersOfANICGoToItsWorkload(t *testing.T) {
	h := nicHandler(cache.NICHolders{Workloads: []*cache.WorkloadInfo{
		cache.NewWorkloadInfo(cache.WorkloadInfo{WorkloadUID: "safe-1", WorkloadName: "train-a", WorkloadID: "train-a", Workspace: "ws-a"}, "pj-1"),
	}})
	got := h.relabel([]prompb.TimeSeries{nicSeries("amd_rdma_tx_ucast_pkts", "h1.example.com", "h1", "0002:00:09.0")})
	if len(got) != 2 {
		t.Fatalf("%d copies, want one per uid", len(got))
	}
	for i, uid := range []string{"safe-1", "pj-1"} {
		want := map[string]string{"__name__": "workload_rdma_stat_tx_pkts", "node": "h1.example.com", "hostname": "h1",
			"pcie_bus_id": "0002:00:09.0", "rdma_dev_name": "ionic_0", "workload_name": "train-a",
			"workload_id": "train-a", "workspace": "ws-a", "workload_uid": uid}
		if l := labelsOf(got[i]); !reflect.DeepEqual(l, want) {
			t.Errorf("copy %d = %v\nwant     %v", i, l, want)
		}
	}
	if got := h.relabeled.Load(); got != 2 {
		t.Errorf("relabeled = %d, want 2", got)
	}
}

// Every workload holding a shared NIC gets its counters, marked so that they
// are not added up.
func TestASharedNICIsMarkedForEveryWorkload(t *testing.T) {
	h := nicHandler(cache.NICHolders{Shared: true, Workloads: []*cache.WorkloadInfo{{WorkloadUID: "a"}, {WorkloadUID: "b"}}})
	got := h.relabel([]prompb.TimeSeries{nicSeries("amd_rdma_req_tx_loc_err", "h1", "h1", "0002:00:09.0")})
	if len(got) != 2 {
		t.Fatalf("%d series, want one per workload", len(got))
	}
	for i, uid := range []string{"a", "b"} {
		l := labelsOf(got[i])
		if l["workload_uid"] != uid || l["nic_shared"] != "true" || l["__name__"] != "workload_rdma_stat_req_tx_loc_err" || got[i].Samples[0].Value != 7 {
			t.Errorf("series %d = %v %v", i, l, got[i].Samples)
		}
	}
}

// The NIC's Ethernet counters, a NIC nothing holds and another host's NIC are
// not attributed.
func TestOtherNICSeriesAreNotAttributed(t *testing.T) {
	h := nicHandler(cache.NICHolders{Workloads: []*cache.WorkloadInfo{{WorkloadUID: "a"}}})
	for _, s := range []prompb.TimeSeries{
		nicSeries("amd_eth_frames_rx_ok", "h1", "h1", "0002:00:09.0"),
		nicSeries("amd_rdma_tx_ucast_pkts", "h1", "h1", "0002:00:0a.0"),
		nicSeries("amd_rdma_tx_ucast_pkts", "h2", "h2", "0002:00:09.0"),
	} {
		if got := h.relabel([]prompb.TimeSeries{s}); len(got) != 0 {
			t.Errorf("%v attributed: %v", labelsOf(s), labelsOf(got[0]))
		}
	}
	// Without a hostname label the node label is the host.
	s := nicSeries("amd_rdma_tx_ucast_pkts", "h1", "", "0002:00:09.0")
	if got := h.relabel([]prompb.TimeSeries{s}); len(got) != 1 {
		t.Errorf("%d series by the node label, want 1", len(got))
	}
}

func TestEnrichedNameIsRDMAExportersForAMDCounters(t *testing.T) {
	seen := map[string]string{}
	for from, to := range rdmaStatNames {
		if other := seen[to]; other != "" {
			t.Errorf("%s and %s both become %s", from, other, to)
		}
		seen[to] = from
	}
	for name, want := range map[string]string{
		"amd_rdma_resp_rx_outouf_seq": "rdma_stat_out_of_sequence",
		"amd_rdma_rx_cnp_pkts":        "rdma_stat_rx_cnp_pkts",
		"rdma_stat_tx_pkts":           "rdma_stat_tx_pkts",
		"gpu_utilization":             "gpu_utilization",
	} {
		if got := enrichedName(name); got != want {
			t.Errorf("enrichedName(%s) = %s, want %s", name, got, want)
		}
	}
}

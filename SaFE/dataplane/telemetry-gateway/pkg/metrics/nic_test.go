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

func nicHandler(holders ...cache.NICHolder) *Handler {
	return NewHandler(stubLookup{nics: map[string][]cache.NICHolder{cache.AddressKey("h1", "0002:00:09.0"): holders}}, Options{})
}

func TestRDMACountersOfANICGoToItsWorkload(t *testing.T) {
	own := cache.WorkloadInfo{WorkloadName: "train-a", WorkloadID: "train-a", Workspace: "ws-a"}
	safe, job := own, own
	safe.WorkloadUID, job.WorkloadUID = "safe-1", "pj-1"
	h := nicHandler(cache.NICHolder{Info: &safe}, cache.NICHolder{Info: &job})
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

// Each uid gets the NIC's counters once, so a sum by workload_uid is the NIC's
// own value, and only the uids that share the NIC are marked.
func TestASharedNICIsMarkedPerUID(t *testing.T) {
	h := nicHandler(
		cache.NICHolder{Info: &cache.WorkloadInfo{WorkloadUID: "root"}},
		cache.NICHolder{Info: &cache.WorkloadInfo{WorkloadUID: "a", WorkloadID: "child-a"}, Shared: true},
		cache.NICHolder{Info: &cache.WorkloadInfo{WorkloadUID: "b", WorkloadID: "child-b"}, Shared: true})
	sum, shared, ids := map[string]float64{}, map[string]string{}, map[string]string{}
	for _, s := range h.relabel([]prompb.TimeSeries{nicSeries("amd_rdma_req_tx_loc_err", "h1", "h1", "0002:00:09.0")}) {
		l := labelsOf(s)
		if l["__name__"] != "workload_rdma_stat_req_tx_loc_err" {
			t.Errorf("name = %s", l["__name__"])
		}
		sum[l["workload_uid"]] += s.Samples[0].Value
		shared[l["workload_uid"]], ids[l["workload_uid"]] = l["nic_shared"], l["workload_id"]
	}
	if want := map[string]float64{"root": 7, "a": 7, "b": 7}; !reflect.DeepEqual(sum, want) {
		t.Errorf("sum by workload_uid = %v, want %v", sum, want)
	}
	if want := map[string]string{"root": "", "a": "true", "b": "true"}; !reflect.DeepEqual(shared, want) {
		t.Errorf("nic_shared = %v, want %v", shared, want)
	}
	if want := map[string]string{"root": "", "a": "child-a", "b": "child-b"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("workload_id = %v, want %v", ids, want)
	}
}

// A counter with no NIC binding, resolved by its pod as on a Kubernetes node,
// keeps the AMD exporter's name: rdma-exporter may write the other one there.
func TestOnlyACounterOfABoundNICIsRenamed(t *testing.T) {
	info := &cache.WorkloadInfo{WorkloadUID: "a"}
	h := NewHandler(stubLookup{
		nics: map[string][]cache.NICHolder{cache.AddressKey("h1", "0002:00:09.0"): {{Info: info}}},
		pods: map[string]*cache.WorkloadInfo{"train-0": info},
	}, Options{})
	for address, want := range map[string]string{
		"0002:00:09.0": "workload_rdma_stat_tx_pkts",
		"0002:00:0a.0": "workload_amd_rdma_tx_ucast_pkts",
	} {
		s := nicSeries("amd_rdma_tx_ucast_pkts", "h1", "h1", address)
		s.Labels = append(s.Labels, prompb.Label{Name: "pod", Value: "train-0"})
		got := h.relabel([]prompb.TimeSeries{s})
		if len(got) != 1 {
			t.Fatalf("%s: %d series, want 1", address, len(got))
		}
		if l := labelsOf(got[0]); l["__name__"] != want || l["workload_uid"] != "a" || l["nic_shared"] != "" {
			t.Errorf("%s: %v, want %s of a", address, l, want)
		}
	}
}

// The NIC's Ethernet counters, a NIC nothing holds and another host's NIC are
// not attributed.
func TestOtherNICSeriesAreNotAttributed(t *testing.T) {
	h := nicHandler(cache.NICHolder{Info: &cache.WorkloadInfo{WorkloadUID: "a"}})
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

func TestRDMAStatNameIsRDMAExporters(t *testing.T) {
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
	} {
		if got := rdmaStatName(name); got != want {
			t.Errorf("rdmaStatName(%s) = %s, want %s", name, got, want)
		}
	}
}

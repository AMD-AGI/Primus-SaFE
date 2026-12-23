/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package metrics

import (
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

const (
	// amdRDMAPrefix starts the RDMA counters of AMD's network metrics exporter,
	// which runs on the hosts of virtual-kubelet nodes.
	amdRDMAPrefix = "amd_rdma_"
	// rdmaStatPrefix starts the same counters as rdma-exporter names them on
	// Kubernetes nodes.
	rdmaStatPrefix = "rdma_stat_"
	// nicSharedLabel marks the counters of a NIC that pods outside the series'
	// workload_uid hold too. Each uid gets the whole NIC's value, so these series
	// must not be added up across workloads.
	nicSharedLabel = "nic_shared"
)

// rdmaStatNames maps the AMD exporter's names, without their prefix, to
// rdma-exporter's where the two count the same thing under another name. Any
// other counter keeps its name after rdmaStatPrefix.
var rdmaStatNames = map[string]string{
	"rx_ucast_pkts":           "rx_pkts",
	"tx_ucast_pkts":           "tx_pkts",
	"tx_cnp_pkts":             "np_cnp_sent",
	"rx_ecn_pkts":             "np_ecn_marked_roce_packets",
	"req_rx_pkt_seq_err":      "packet_seq_err",
	"req_rx_impl_nak_seq_err": "implied_nak_seq_err",
	"req_rx_rnr_retry_err":    "rnr_nak_retry_err",
	"req_tx_retry_excd_err":   "max_retry_exceeded",
	"req_rx_cqe_err":          "req_cqe_error",
	"req_rx_cqe_flush":        "req_cqe_flush_error",
	"req_rx_rmt_acc_err":      "req_remote_access_errors",
	"req_rx_rmt_req_err":      "req_remote_invalid_request",
	"resp_rx_cqe_err":         "resp_cqe_error",
	"resp_rx_cqe_flush":       "resp_cqe_flush_error",
	"resp_rx_loc_len_err":     "resp_local_length_error",
	"resp_tx_rmt_acc_err":     "resp_remote_access_errors",
	"resp_rx_dup_request":     "duplicate_request",
	"resp_rx_outof_buf":       "out_of_buffer",
	// Spelled this way by the exporter.
	"resp_rx_outouf_seq": "out_of_sequence",
}

// rdmaStatName is rdma-exporter's name for a counter of the AMD exporter. Only
// the series attributed through a NIC binding, those of virtual-kubelet hosts,
// take it: on a Kubernetes node both exporters may run, and under one name a sum
// by node would count every packet twice.
func rdmaStatName(name string) string {
	rest := strings.TrimPrefix(name, amdRDMAPrefix)
	if mapped, ok := rdmaStatNames[rest]; ok {
		rest = mapped
	}
	return rdmaStatPrefix + rest
}

// nicHolders are the uids an AMD RDMA counter is attributed to through the NIC
// bindings; none for any other series.
func (h *Handler) nicHolders(labels map[string]string) []cache.NICHolder {
	if !strings.HasPrefix(labels["__name__"], amdRDMAPrefix) {
		return nil
	}
	// The binding names the short host name. The exporter carries it as
	// hostname; node is set by the scraper and may be the long one.
	for _, node := range []string{labels["hostname"], labels["node"]} {
		if holders := h.cache.LookupNIC(node, labels["pcie_bus_id"]); len(holders) > 0 {
			return holders
		}
	}
	return nil
}

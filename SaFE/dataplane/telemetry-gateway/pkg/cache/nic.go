/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync/atomic"

	"k8s.io/klog/v2"
)

// DefaultNICBindingMetric is Autopilot's NIC-to-pod binding: one series per
// RDMA device of a virtual-kubelet node and container given that device.
const DefaultNICBindingMetric = "autopilot_nic_pod_binding"

// nicBindingLabels follows autopilot_nic_pod_binding. It names the pod only:
// there is no device index and no workload uid.
func nicBindingLabels() BindingLabels {
	return BindingLabels{Node: "hostname", Address: "nic_bdf", PodUID: "pod_uuid"}
}

// NICHolders is who holds a NIC. Unlike a GPU, a NIC can be given to several
// pods at once: on a user-profile node every pod that asks for RDMA gets every
// NIC. Its counters are the whole NIC's and cannot be split between them.
type NICHolders struct {
	// Workloads are the workloads of the pods, each once, ordered by uid.
	Workloads []*WorkloadInfo
	// Shared is set when the pods are not all of one workload, a pod of no
	// known workload included: the counters are then no single workload's.
	Shared bool
}

var (
	nicBindingQueryFailures atomic.Uint64
	nicBindingEntries       atomic.Int64
)

// EnableNICBindings makes every refresh query Autopilot's NIC binding metric,
// which LookupNIC answers from. A no-op when cfg.QueryURL is empty. Call
// before Start.
func (c *WorkloadCache) EnableNICBindings(cfg BindingConfig) {
	if cfg.QueryURL == "" {
		return
	}
	if cfg.Metric == "" {
		cfg.Metric = DefaultNICBindingMetric
	}
	cfg.Labels = nicBindingLabels()
	s := newBindingSource(cfg)
	s.failures = &nicBindingQueryFailures
	c.nicBindings = s
	klog.Infof("WorkloadCache NIC bindings enabled: metric=%s max_stale=%v", s.cfg.Metric, s.cfg.MaxStale)
}

// loadNICBindings queries the NIC binding metric; none when it is not enabled.
func (c *WorkloadCache) loadNICBindings(ctx context.Context) []gpuBinding {
	if c.nicBindings == nil {
		return nil
	}
	return c.nicBindings.current(ctx)
}

// buildNICMap resolves the pods holding each NIC to their workloads, keyed by
// AddressKey. A NIC held only by pods of no known workload is left out. It also
// returns how many bindings resolved.
func buildNICMap(bindings []gpuBinding, byPod map[string]*WorkloadInfo) (map[string]NICHolders, int) {
	type holders struct {
		byUID   map[string]*WorkloadInfo
		unknown bool
	}
	nics := map[string]*holders{}
	used := 0
	for _, b := range bindings {
		if b.address == "" {
			continue
		}
		key := AddressKey(b.node, b.address)
		h := nics[key]
		if h == nil {
			h = &holders{byUID: map[string]*WorkloadInfo{}}
			nics[key] = h
		}
		info := byPod[b.podUID]
		if info == nil {
			h.unknown = true
			continue
		}
		used++
		h.byUID[info.WorkloadUID] = info
	}

	out := make(map[string]NICHolders, len(nics))
	for key, h := range nics {
		if len(h.byUID) == 0 {
			continue
		}
		workloads := make([]*WorkloadInfo, 0, len(h.byUID))
		for _, info := range h.byUID {
			workloads = append(workloads, info)
		}
		sort.Slice(workloads, func(i, j int) bool { return workloads[i].WorkloadUID < workloads[j].WorkloadUID })
		out[key] = NICHolders{Workloads: workloads, Shared: h.unknown || len(workloads) > 1}
	}
	return out, used
}

// LookupNIC returns the workloads holding the NIC at a PCI address of a node,
// none when no binding names it.
func (c *WorkloadCache) LookupNIC(nodeName, address string) NICHolders {
	if nodeName == "" || address == "" {
		return NICHolders{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nicWorkloadMap[AddressKey(nodeName, address)]
}

// writeNICBindingMetrics writes the NIC binding metrics in the Prometheus text
// format.
func writeNICBindingMetrics(w io.Writer) {
	fmt.Fprintf(w, "# HELP telemetry_gateway_nic_binding_query_failures_total Failed queries for the Autopilot NIC-to-pod binding metric.\n")
	fmt.Fprintf(w, "# TYPE telemetry_gateway_nic_binding_query_failures_total counter\n")
	fmt.Fprintf(w, "telemetry_gateway_nic_binding_query_failures_total %d\n", nicBindingQueryFailures.Load())
	fmt.Fprintf(w, "# HELP telemetry_gateway_nic_binding_entries NIC-to-pod bindings currently used for workload attribution.\n")
	fmt.Fprintf(w, "# TYPE telemetry_gateway_nic_binding_entries gauge\n")
	fmt.Fprintf(w, "telemetry_gateway_nic_binding_entries %d\n", nicBindingEntries.Load())
}

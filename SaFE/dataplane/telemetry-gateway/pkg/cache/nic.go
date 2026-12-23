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

// NICHolder is one workload uid the counters of a NIC are attributed to: the
// workload of a pod holding it, or an ancestor of one. Unlike a GPU, a NIC can
// be given to several pods at once: on a user-profile node every pod that asks
// for RDMA gets every NIC. Its counters are the whole NIC's and cannot be split
// between them.
type NICHolder struct {
	// Info has the uid as WorkloadUID and no ancestors, which are holders of
	// their own. A field the pods under the uid do not agree on is empty, such
	// as the WorkloadID of a root whose children both hold the NIC.
	Info *WorkloadInfo
	// Shared is set when a pod that is not under the uid holds the NIC too, a
	// pod of no known workload included: the counters are then not the uid's
	// alone.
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

// buildNICMap resolves the pods holding each NIC to the uids its counters are
// attributed to, keyed by AddressKey. A NIC held only by pods of no known
// workload is left out. It also returns how many bindings resolved.
func buildNICMap(bindings []gpuBinding, byPod map[string]*WorkloadInfo) (map[string][]NICHolder, int) {
	// The pods of each NIC, each once however many of its containers have it.
	nics := map[string]map[string]*WorkloadInfo{}
	used := 0
	for _, b := range bindings {
		if b.address == "" {
			continue
		}
		key := AddressKey(b.node, b.address)
		if nics[key] == nil {
			nics[key] = map[string]*WorkloadInfo{}
		}
		info := byPod[b.podUID]
		nics[key][b.podUID] = info
		if info != nil {
			used++
		}
	}

	out := make(map[string][]NICHolder, len(nics))
	for key, pods := range nics {
		if holders := nicHolders(pods); len(holders) > 0 {
			out[key] = holders
		}
	}
	return out, used
}

// nicHolders are the uids the pods of one NIC are under, each once and ordered
// by uid; a pod of no known workload has a nil value. One entry per uid, and not
// per pod or workload, keeps a sum by workload_uid at the NIC's own value.
func nicHolders(pods map[string]*WorkloadInfo) []NICHolder {
	type under struct {
		info *WorkloadInfo
		pods int
	}
	byUID := map[string]*under{}
	for _, info := range pods {
		if info == nil {
			continue
		}
		for _, uid := range append([]string{info.WorkloadUID}, info.AncestorUIDs...) {
			u := byUID[uid]
			if u == nil {
				own := *info
				own.WorkloadUID, own.AncestorUIDs = uid, nil
				byUID[uid] = &under{info: &own, pods: 1}
				continue
			}
			u.info.keepCommon(info)
			u.pods++
		}
	}
	holders := make([]NICHolder, 0, len(byUID))
	for _, u := range byUID {
		holders = append(holders, NICHolder{Info: u.info, Shared: u.pods < len(pods)})
	}
	sort.Slice(holders, func(i, j int) bool { return holders[i].Info.WorkloadUID < holders[j].Info.WorkloadUID })
	return holders
}

// keepCommon empties the labels of w that other does not share. Only for a
// WorkloadInfo the cache does not hold yet.
func (w *WorkloadInfo) keepCommon(other *WorkloadInfo) {
	for _, f := range []struct {
		own   *string
		other string
	}{
		{&w.WorkloadName, other.WorkloadName},
		{&w.WorkloadID, other.WorkloadID},
		{&w.Workspace, other.Workspace},
		{&w.User, other.User},
		{&w.Namespace, other.Namespace},
		{&w.InfraType, other.InfraType},
		{&w.Type, other.Type},
	} {
		if *f.own != f.other {
			*f.own = ""
		}
	}
}

// LookupNIC returns the uids the counters of the NIC at a PCI address of a node
// are attributed to, none when no binding names it.
func (c *WorkloadCache) LookupNIC(nodeName, address string) []NICHolder {
	if nodeName == "" || address == "" {
		return nil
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

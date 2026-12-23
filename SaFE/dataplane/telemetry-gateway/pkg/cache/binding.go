/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/klog/v2"
)

const (
	DefaultBindingMetric   = "autopilot_gpu_pod_binding"
	DefaultBindingMaxStale = 10 * time.Minute
	bindingQueryTimeout    = 10 * time.Second
)

// BindingConfig points the cache at one of Autopilot's device-to-pod binding
// metrics, autopilot_gpu_pod_binding by default. Autopilot is the allocator in
// SaFE clusters, so its binding is the ground truth for which workload holds a
// GPU, ahead of what device-exporter infers from containerd. NIC bindings are
// read by EnableNICBindings: several pods can hold one NIC, which the overlay
// here, one workload per device, cannot say.
type BindingConfig struct {
	// QueryURL is a Prometheus-compatible instant-query endpoint, e.g.
	// http://vmselect:8481/select/0/prometheus/api/v1/query. Empty disables
	// bindings.
	QueryURL string
	Metric   string
	// MaxStale bounds how long the last successful result is kept while the
	// query fails. Past it the bindings are dropped rather than left to
	// attribute GPUs to workloads that may have moved.
	MaxStale time.Duration
	Labels   BindingLabels
}

// BindingLabels names the labels of the binding metric.
type BindingLabels struct {
	Node        string `yaml:"node"`
	GPUIndex    string `yaml:"gpu_index"`
	Address     string `yaml:"address"`
	PodUID      string `yaml:"pod_uid"`
	WorkloadUID string `yaml:"workload_uid"`
}

// DefaultBindingLabels follows autopilot_gpu_pod_binding. Its node label is
// the virtual kubelet name; hostname is the physical host the AMD exporter
// reports, so it is the node key.
func DefaultBindingLabels() BindingLabels {
	return BindingLabels{
		Node:        "hostname",
		GPUIndex:    "gpu_id",
		Address:     "gpu_bdf",
		PodUID:      "pod_uuid",
		WorkloadUID: "primus_safe_workload_uid",
	}
}

var (
	bindingQueryFailures atomic.Uint64
	bindingEntries       atomic.Int64
)

// BindingQueryFailures is the number of binding queries that failed since the
// process started.
func BindingQueryFailures() uint64 { return bindingQueryFailures.Load() }

// BindingEntries is the number of bindings currently attributing a GPU.
func BindingEntries() int64 { return bindingEntries.Load() }

// WriteBindingMetrics writes the GPU and NIC binding metrics in the Prometheus
// text format, for hosts without a client_golang registry.
func WriteBindingMetrics(w io.Writer) {
	fmt.Fprintf(w, "# HELP telemetry_gateway_gpu_binding_query_failures_total Failed queries for the Autopilot GPU-to-pod binding metric.\n")
	fmt.Fprintf(w, "# TYPE telemetry_gateway_gpu_binding_query_failures_total counter\n")
	fmt.Fprintf(w, "telemetry_gateway_gpu_binding_query_failures_total %d\n", BindingQueryFailures())
	fmt.Fprintf(w, "# HELP telemetry_gateway_gpu_binding_entries GPU-to-pod bindings currently used for workload attribution.\n")
	fmt.Fprintf(w, "# TYPE telemetry_gateway_gpu_binding_entries gauge\n")
	fmt.Fprintf(w, "telemetry_gateway_gpu_binding_entries %d\n", BindingEntries())
	writeNICBindingMetrics(w)
}

// gpuBinding is one GPU held by one pod, as the binding metric reports it.
// Either index or address identifies the GPU on the node.
type gpuBinding struct {
	node        string
	index       string
	address     string
	podUID      string
	workloadUID string
}

// bindingSource queries one binding metric and keeps the last good result.
// Only the database loads call it, and they run one at a time, so it needs no
// lock of its own.
type bindingSource struct {
	cfg    BindingConfig
	client *http.Client
	now    func() time.Time
	// failures counts the failed queries of this source's kind.
	failures *atomic.Uint64

	last   []gpuBinding
	lastOK time.Time
}

func newBindingSource(cfg BindingConfig) *bindingSource {
	if cfg.Metric == "" {
		cfg.Metric = DefaultBindingMetric
	}
	if cfg.MaxStale <= 0 {
		cfg.MaxStale = DefaultBindingMaxStale
	}
	def := DefaultBindingLabels()
	for _, l := range []struct {
		got *string
		def string
	}{
		{&cfg.Labels.Node, def.Node},
		{&cfg.Labels.GPUIndex, def.GPUIndex},
		{&cfg.Labels.Address, def.Address},
		{&cfg.Labels.PodUID, def.PodUID},
		{&cfg.Labels.WorkloadUID, def.WorkloadUID},
	} {
		if *l.got == "" {
			*l.got = l.def
		}
	}
	return &bindingSource{cfg: cfg, client: &http.Client{Timeout: bindingQueryTimeout}, now: time.Now, failures: &bindingQueryFailures}
}

// current returns the bindings for this refresh: a fresh result, or the last
// good one while it is younger than MaxStale.
func (s *bindingSource) current(ctx context.Context) []gpuBinding {
	b, err := s.fetch(ctx)
	if err == nil {
		s.last, s.lastOK = b, s.now()
		return b
	}
	s.failures.Add(1)
	if s.last == nil {
		klog.Warningf("WorkloadCache binding query failed: %v", err)
		return nil
	}
	if age := s.now().Sub(s.lastOK); age <= s.cfg.MaxStale {
		klog.Warningf("WorkloadCache binding query failed, keeping bindings from %s ago: %v", age.Round(time.Second), err)
		return s.last
	}
	klog.Warningf("WorkloadCache binding query failed and the last result is older than %s, dropping it: %v", s.cfg.MaxStale, err)
	s.last = nil
	return nil
}

func (s *bindingSource) fetch(ctx context.Context) ([]gpuBinding, error) {
	u, err := url.Parse(s.cfg.QueryURL)
	if err != nil {
		return nil, fmt.Errorf("binding_query_url: %w", err)
	}
	q := u.Query()
	q.Set("query", s.cfg.Metric)
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, bindingQueryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}

	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("query status %q: %s", out.Status, out.Error)
	}
	if out.Data.ResultType != "vector" {
		return nil, fmt.Errorf("result type %q, want vector", out.Data.ResultType)
	}

	l := s.cfg.Labels
	bindings := make([]gpuBinding, 0, len(out.Data.Result))
	for _, r := range out.Data.Result {
		// A zero sample is a binding Autopilot reports as released.
		if v, ok := r.Value[1].(string); !ok || !positive(v) {
			continue
		}
		b := gpuBinding{
			node:        r.Metric[l.Node],
			index:       r.Metric[l.GPUIndex],
			address:     r.Metric[l.Address],
			podUID:      r.Metric[l.PodUID],
			workloadUID: r.Metric[l.WorkloadUID],
		}
		if b.node == "" || (b.index == "" && b.address == "") || (b.podUID == "" && b.workloadUID == "") {
			continue
		}
		bindings = append(bindings, b)
	}
	return bindings, nil
}

func positive(v string) bool {
	f, err := strconv.ParseFloat(v, 64)
	return err == nil && f > 0
}

// bindingOverlay is the bindings resolved to workloads, keyed the way the
// address and node-device maps are. It is laid over those maps after they
// are loaded, so a binding wins over the containerd-derived attribution of
// the same GPU.
type bindingOverlay struct {
	address map[string]*WorkloadInfo // AddressKey(node, address)
	device  map[string]*WorkloadInfo // node + ":" + index
}

// buildBindingOverlay resolves each binding to a workload, by its pod uid
// first, whose index entry carries every ancestor of the pod, and its workload
// uid second, and keys it by every address and index it covers. gpuIndex
// (AddressKey -> GPU index) translates between the two, so a binding that
// names only one still overrides an entry keyed by the other. It also returns
// how many bindings resolved.
func buildBindingOverlay(bindings []gpuBinding, byWorkload, byPod map[string]*WorkloadInfo, gpuIndex map[string]string) (bindingOverlay, int) {
	o := bindingOverlay{address: map[string]*WorkloadInfo{}, device: map[string]*WorkloadInfo{}}
	indexAddrs := map[string][]string{} // node:index -> addresses
	for key, idx := range gpuIndex {
		node, addr, ok := strings.Cut(key, "|")
		if !ok || idx == "" {
			continue
		}
		indexAddrs[node+":"+idx] = append(indexAddrs[node+":"+idx], addr)
	}

	used := 0
	for _, b := range bindings {
		info := byPod[b.podUID]
		if info == nil {
			info = byWorkload[b.workloadUID]
		}
		if info == nil {
			continue
		}
		used++
		index := b.index
		if index == "" {
			index = gpuIndex[AddressKey(b.node, b.address)]
		}
		if index != "" {
			o.device[b.node+":"+index] = info
		}
		addrs := indexAddrs[b.node+":"+index]
		if b.address != "" {
			addrs = []string{b.address}
		}
		for _, addr := range addrs {
			o.address[AddressKey(b.node, addr)] = info
		}
	}
	return o, used
}

func (o bindingOverlay) apply(addressMap, deviceMap map[string]*WorkloadInfo) {
	for k, v := range o.address {
		addressMap[k] = v
	}
	for k, v := range o.device {
		deviceMap[k] = v
	}
}

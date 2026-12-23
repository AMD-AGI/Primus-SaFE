/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package metrics receives Prometheus remote write requests from VMAgent,
// relabels metrics with workload dimensions, and forwards to VictoriaMetrics.
package metrics

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// WorkloadLookup resolves a workload from the identities a metric's labels
// carry. Implemented by the gateway's WorkloadCache; an interface here so the
// resolution order can be tested without standing up a database.
type WorkloadLookup interface {
	LookupByAddress(nodeName, address string) *cache.WorkloadInfo
	LookupByNodeDevice(nodeName, gpuID string) *cache.WorkloadInfo
	LookupByPodName(podName string) *cache.WorkloadInfo
	LookupByPodUID(podUID string) *cache.WorkloadInfo
	LookupNIC(nodeName, address string) []cache.NICHolder
	Stats() map[string]int
}

// Handler processes Prometheus remote write requests.
type Handler struct {
	cache         WorkloadLookup
	forwardURL    string
	relabelPrefix string
	forwardRaw    bool
	httpClient    *http.Client

	// Optional secondary forward: push only the enriched series whose __name__
	// is in globalMetrics to globalForwardURL (e.g. a global VictoriaMetrics).
	globalForwardURL string
	globalMetrics    map[string]struct{}
	globalClient     *http.Client

	received  atomic.Int64
	relabeled atomic.Int64
	forwarded atomic.Int64
}

// Options configures a Handler.
type Options struct {
	// ForwardURL receives the enriched series, and the raw ones too when
	// ForwardRaw is set.
	ForwardURL    string
	RelabelPrefix string

	// ForwardRaw re-sends received series unchanged, so storage keeps the
	// original metric names and not only the enriched copies. Leave it on
	// unless something else already delivers the same series to ForwardURL;
	// see MetricsConfig.ForwardRaw for why the gateway cannot decide this.
	ForwardRaw bool

	// GlobalForwardURL (optional) receives a filtered subset of the enriched
	// series — those whose __name__ is in GlobalForwardMetrics — in addition to
	// ForwardURL. GlobalInsecure skips TLS verification for that target
	// (self-signed ingress).
	GlobalForwardURL     string
	GlobalForwardMetrics []string
	GlobalInsecure       bool
}

// NewHandler creates a metrics handler.
func NewHandler(wc WorkloadLookup, opts Options) *Handler {
	if opts.RelabelPrefix == "" {
		opts.RelabelPrefix = "workload_"
	}
	h := &Handler{
		cache:         wc,
		forwardURL:    opts.ForwardURL,
		relabelPrefix: opts.RelabelPrefix,
		forwardRaw:    opts.ForwardRaw,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		globalForwardURL: opts.GlobalForwardURL,
	}
	if !opts.ForwardRaw {
		klog.Infof("Raw metrics forward disabled: only enriched series are sent to %s", opts.ForwardURL)
	}
	if opts.GlobalForwardURL != "" && len(opts.GlobalForwardMetrics) > 0 {
		h.globalMetrics = make(map[string]struct{}, len(opts.GlobalForwardMetrics))
		for _, m := range opts.GlobalForwardMetrics {
			h.globalMetrics[m] = struct{}{}
		}
		tr := &http.Transport{}
		if opts.GlobalInsecure {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		h.globalClient = &http.Client{Timeout: 10 * time.Second, Transport: tr}
		klog.Infof("Global metrics forward enabled: url=%s metrics=%v insecure=%v",
			opts.GlobalForwardURL, opts.GlobalForwardMetrics, opts.GlobalInsecure)
	}
	return h
}

// HandleRemoteWrite is the HTTP handler for POST /api/v1/write.
// It receives Snappy-compressed protobuf (Prometheus remote write protocol),
// relabels metrics with workload info, and forwards to VictoriaMetrics.
func (h *Handler) HandleRemoteWrite(w http.ResponseWriter, r *http.Request) {
	compressed, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	data, err := snappy.Decode(nil, compressed)
	if err != nil {
		http.Error(w, "snappy decode: "+err.Error(), http.StatusBadRequest)
		return
	}

	var writeReq prompb.WriteRequest
	if err := writeReq.Unmarshal(data); err != nil {
		http.Error(w, "protobuf unmarshal: "+err.Error(), http.StatusBadRequest)
		return
	}

	h.received.Add(int64(len(writeReq.Timeseries)))

	if h.forwardURL != "" {
		// A failed write to the primary store answers 503, so vmagent keeps the batch in its queue
		// and retries it rather than dropping it. A retried batch may write some samples twice, which
		// the store deduplicates.
		failed := false
		// Raw first, so storage keeps the original names (gpu_utilization etc.)
		// and not just the enriched copies: relabel drops every series it cannot
		// tie to a workload, which is most of them.
		if h.forwardRaw {
			if err := h.forward(writeReq.Timeseries); err != nil {
				klog.Warningf("Forward raw failed: %v", err)
				failed = true
			}
		}

		relabeled := h.relabel(writeReq.Timeseries)
		if len(relabeled) > 0 {
			if err := h.forward(relabeled); err != nil {
				klog.Warningf("Forward relabeled failed: %v", err)
				failed = true
			}

			// Secondary: push only the allow-listed enriched series (e.g.
			// workload-level GPU metrics) to the global VictoriaMetrics.
			if h.globalClient != nil {
				if subset := h.filterByName(relabeled); len(subset) > 0 {
					if err := h.forwardTo(h.globalClient, h.globalForwardURL, subset); err != nil {
						klog.V(1).Infof("Global forward failed: %v", err)
					}
				}
			}
		}
		if failed {
			http.Error(w, "forward to the metric store failed", http.StatusServiceUnavailable)
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// HandleStats returns handler statistics.
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	stats := h.cache.Stats()
	fmt.Fprintf(w, "received_total: %d\nrelabeled_total: %d\nforwarded_total: %d\ncache_pods: %d\ncache_uids: %d\ncache_devices: %d\ncache_addresses: %d\ncache_nics: %d\ncache_jobs: %d\ncache_ambiguous_nodes: %d\n",
		h.received.Load(), h.relabeled.Load(), h.forwarded.Load(),
		stats["pod_workload"], stats["pod_uid_workload"], stats["node_device_workload"],
		stats["address_workload"], stats["nic_workload"], stats["job_workload"], stats["ambiguous_nodes"])
}

// relabel adds workload dimensions to time series that can be mapped to a workload.
// A copy of each metric is emitted per UID: the workload's own UID plus every
// ancestor workload UID. This lets Grafana dashboards filter/roll up at any
// workload level while keeping the leaf UID queryable. The counters of a NIC found
// through its bindings are emitted once per UID its pods are under, marked
// nic_shared for a UID that does not hold the NIC alone.
func (h *Handler) relabel(timeseries []prompb.TimeSeries) []prompb.TimeSeries {
	var result []prompb.TimeSeries

	for _, ts := range timeseries {
		labelMap := labelsToMap(ts.Labels)

		holders := h.nicHolders(labelMap)
		name := labelMap["__name__"]
		if len(holders) > 0 {
			name = rdmaStatName(name)
		} else if info := h.resolveWorkload(labelMap); info != nil {
			holders = []cache.NICHolder{{Info: info}}
		} else {
			continue
		}

		// Filter negative samples once for all copies.
		var samples []prompb.Sample
		for _, s := range ts.Samples {
			if s.Value >= 0 {
				samples = append(samples, s)
			}
		}
		if len(samples) == 0 {
			continue
		}

		for _, holder := range holders {
			copies := h.enrich(name, ts.Labels, labelMap, samples, holder.Info, holder.Shared)
			h.relabeled.Add(int64(len(copies)))
			result = append(result, copies...)
		}
	}

	return result
}

// enrich returns the copies of a series for one workload, under name after the
// prefix: one for its UID and one for every ancestor's.
func (h *Handler) enrich(name string, seriesLabels []prompb.Label, labelMap map[string]string, samples []prompb.Sample,
	info *cache.WorkloadInfo, shared bool) []prompb.TimeSeries {
	// Build base labels (everything except workload_uid).
	baseLabels := make([]prompb.Label, 0, len(seriesLabels)+7)
	for _, l := range seriesLabels {
		if l.Name == "__name__" {
			l = prompb.Label{Name: "__name__", Value: h.relabelPrefix + name}
		}
		baseLabels = append(baseLabels, l)
	}
	baseLabels = append(baseLabels,
		prompb.Label{Name: "workload_name", Value: info.WorkloadName},
	)
	if info.User != "" {
		baseLabels = append(baseLabels, prompb.Label{Name: "workload_user", Value: info.User})
	}
	if info.Namespace != "" {
		baseLabels = append(baseLabels, prompb.Label{Name: "workload_namespace", Value: info.Namespace})
	}
	if info.Type != "" {
		baseLabels = append(baseLabels, prompb.Label{Name: "workload_type", Value: info.Type})
	}
	if shared {
		baseLabels = append(baseLabels, prompb.Label{Name: nicSharedLabel, Value: "true"})
	}
	// The SaFE id and workspace, so a ticket's workload id goes straight
	// into PromQL. A label the series already carries is left as it is.
	for _, l := range []prompb.Label{{Name: "workload_id", Value: info.WorkloadID}, {Name: "workspace", Value: info.Workspace}} {
		if l.Value != "" && labelMap[l.Name] == "" {
			baseLabels = append(baseLabels, l)
		}
	}

	// Emit metrics for the workload UID plus every ancestor workload UID,
	// so dashboards can roll up at any level.
	uids := make([]string, 0, 1+len(info.AncestorUIDs))
	uids = append(uids, info.WorkloadUID)
	uids = append(uids, info.AncestorUIDs...)

	out := make([]prompb.TimeSeries, 0, len(uids))
	for _, uid := range uids {
		labels := make([]prompb.Label, len(baseLabels), len(baseLabels)+1)
		copy(labels, baseLabels)
		labels = append(labels, prompb.Label{Name: "workload_uid", Value: uid})
		out = append(out, prompb.TimeSeries{Labels: labels, Samples: samples})
	}
	return out
}

// resolveWorkload tries multiple strategies to map a metric to a workload.
func (h *Handler) resolveWorkload(labels map[string]string) *cache.WorkloadInfo {
	nodeName := labels["primus_lens_node_name"]
	if nodeName == "" {
		nodeName = labels["node"]
	}

	// Strategy 1: physical device address (PCIe BDF) -> workload, via persisted
	// workload_instance_device. The authoritative K8s metric-join anchor (ADR D8). The BDF is
	// scoped to the node, since the same slot exists on every other node.
	if addr := labels["address"]; addr != "" {
		if info := h.cache.LookupByAddress(nodeName, addr); info != nil {
			return info
		}
	}

	// Strategy 1b: node + GPU index -> workload. Slurm only (no workload_instance_device);
	// also covers K8s metrics still missing an address label during migration.
	if nodeName != "" {
		for _, deviceLabel := range []string{"gpu_id", "gpu", "device"} {
			if deviceID, ok := labels[deviceLabel]; ok {
				if info := h.cache.LookupByNodeDevice(nodeName, deviceID); info != nil {
					return info
				}
			}
		}
	}

	// Strategy 2: pod name -> workload (K8s)
	podName := labels["pod"]
	if podName == "" {
		podName = labels["pod_name"]
	}
	if podName == "" {
		podName = labels["exported_pod"]
	}
	if podName != "" {
		if info := h.cache.LookupByPodName(podName); info != nil {
			return info
		}
	}

	// Strategy 3: pod UID -> workload (K8s)
	if uid, ok := labels["uid"]; ok && uid != "" {
		if info := h.cache.LookupByPodUID(uid); info != nil {
			return info
		}
	}

	return nil
}

// filterByName returns the subset of timeseries whose __name__ is in the
// globalMetrics allow-list. Used to send only workload-level metrics to global.
func (h *Handler) filterByName(timeseries []prompb.TimeSeries) []prompb.TimeSeries {
	var out []prompb.TimeSeries
	for _, ts := range timeseries {
		for _, l := range ts.Labels {
			if l.Name == "__name__" {
				if _, ok := h.globalMetrics[l.Value]; ok {
					out = append(out, ts)
				}
				break
			}
		}
	}
	return out
}

// forward marshals relabeled time series and sends to the primary VictoriaMetrics.
func (h *Handler) forward(timeseries []prompb.TimeSeries) error {
	return h.forwardTo(h.httpClient, h.forwardURL, timeseries)
}

// forwardTo marshals time series (snappy-compressed protobuf) and remote-writes
// them to the given URL using the given client.
func (h *Handler) forwardTo(client *http.Client, url string, timeseries []prompb.TimeSeries) error {
	writeReq := &prompb.WriteRequest{
		Timeseries: timeseries,
	}

	data, err := writeReq.Marshal()
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	compressed := snappy.Encode(nil, data)

	req, err := http.NewRequest("POST", url, bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "snappy")
	req.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("forward request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("forward status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	h.forwarded.Add(int64(len(timeseries)))
	return nil
}

func labelsToMap(labels []prompb.Label) map[string]string {
	m := make(map[string]string, len(labels))
	for _, l := range labels {
		m[l.Name] = l.Value
	}
	return m
}

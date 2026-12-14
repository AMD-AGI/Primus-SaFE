/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpumem

import (
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	containerLabels = []string{"address", "pod_uid", "namespace", "pod", "container"}
	processLabels   = append(append([]string{}, containerLabels...), "container_pid", "binary")
)

// Store holds the latest snapshot and exports it. Until a collection succeeds, and after one fails, it exports only
// the failure, so the series of a node whose data cannot be read go stale instead of repeating old values.
type Store struct {
	containerDesc    *prometheus.Desc
	processDesc      *prometheus.Desc
	unattributedDesc *prometheus.Desc
	successDesc      *prometheus.Desc
	droppedDesc      *prometheus.Desc

	mu   sync.RWMutex
	snap *Snapshot
}

// NewStore returns a Store whose series carry the node label.
func NewStore(node string) *Store {
	nodeLabel := prometheus.Labels{"node": node}
	return &Store{
		containerDesc: prometheus.NewDesc("gpu_container_vram_bytes",
			"GPU memory held by the processes of a container on a GPU, read from KFD, in bytes.",
			containerLabels, nodeLabel),
		processDesc: prometheus.NewDesc("gpu_process_vram_bytes",
			"GPU memory held by one of the 3 processes of a container holding the most on a GPU, in bytes.",
			processLabels, nodeLabel),
		unattributedDesc: prometheus.NewDesc("gpu_unattributed_vram_bytes",
			"GPU memory held by processes outside any container the runtime lists, in bytes.",
			[]string{"address"}, nodeLabel),
		successDesc: prometheus.NewDesc("device_exporter_gpu_vram_collect_success",
			"Whether the last collection of GPU memory per container succeeded.",
			nil, nodeLabel),
		droppedDesc: prometheus.NewDesc("device_exporter_gpu_vram_dropped_containers",
			"Container and GPU pairs left out of the last collection because the node had more than the limit.",
			nil, nodeLabel),
	}
}

// Set publishes a successful collection.
func (s *Store) Set(snap Snapshot) {
	s.mu.Lock()
	s.snap = &snap
	s.mu.Unlock()
}

// Fail drops the last snapshot after a failed collection.
func (s *Store) Fail() {
	s.mu.Lock()
	s.snap = nil
	s.mu.Unlock()
}

// Describe implements prometheus.Collector.
func (s *Store) Describe(ch chan<- *prometheus.Desc) {
	ch <- s.containerDesc
	ch <- s.processDesc
	ch <- s.unattributedDesc
	ch <- s.successDesc
	ch <- s.droppedDesc
}

// Collect implements prometheus.Collector.
func (s *Store) Collect(ch chan<- prometheus.Metric) {
	s.mu.RLock()
	snap := s.snap
	s.mu.RUnlock()
	if snap == nil {
		gauge(ch, s.successDesc, 0)
		return
	}
	gauge(ch, s.successDesc, 1)
	gauge(ch, s.droppedDesc, float64(snap.Dropped))
	for addr, b := range snap.Unattributed {
		gauge(ch, s.unattributedDesc, float64(b), addr)
	}
	for _, c := range snap.Containers {
		labels := []string{c.Address, c.Container.PodUID, c.Container.Namespace, c.Container.Pod, c.Container.Name}
		gauge(ch, s.containerDesc, float64(c.Bytes), labels...)
		for _, p := range c.Top {
			gauge(ch, s.processDesc, float64(p.Bytes),
				append(labels[:len(labels):len(labels)], strconv.FormatInt(p.ContainerPID, 10), p.Binary)...)
		}
	}
}

// gauge sends a sample, or nothing when a label value is not valid UTF-8: the registry runs collectors on their own
// goroutines, where a panic would end the process.
func gauge(ch chan<- prometheus.Metric, desc *prometheus.Desc, v float64, labels ...string) {
	if m, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, v, labels...); err == nil {
		ch <- m
	}
}

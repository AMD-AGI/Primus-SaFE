/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package statistics is the statistics module of dataplane-api, moved from Robust's aggregator: it
// keeps the cluster overview, the per-workload utilization cache, the hourly statistics by cluster,
// workspace, namespace, node and workload, and the statistics of ended workloads in the robust
// database, and writes the GPUUtilization objects and node_statistic every minute. It runs on the
// replica holding the Lease only.
package statistics

import (
	"fmt"
	"regexp"
	"time"
)

// Config is what the module needs; DefaultConfig fills what a deployment leaves out.
type Config struct {
	// Namespace holds the Lease, the GPUUtilization objects and the windows ConfigMap.
	Namespace string
	// Identity names this replica in the Lease.
	Identity  string
	LeaseName string
	// WindowsConfigMap lists the windows to compute; each key belongs to one writer.
	WindowsConfigMap string

	// Interval runs the overview, the hourly statistics and the ended workloads' statistics, as
	// the aggregator's scrape interval did.
	Interval time.Duration
	// ObjectInterval writes the GPUUtilization objects, node_statistic and the current
	// utilization; SlowObjectInterval replaces it while a round writes more than SlowAbove objects.
	ObjectInterval     time.Duration
	SlowObjectInterval time.Duration
	SlowAbove          int
	// Step is the resolution of every window.
	Step time.Duration
	// DeleteAfter is how long a workload's object stays after the workload ended, and a node's
	// after the node stopped reporting.
	DeleteAfter time.Duration
	// MaxBackfill bounds how far back the hourly statistics catch up after an outage.
	MaxBackfill time.Duration
	// EmptyHourAlert is the run of empty hours a dimension reports as no data.
	EmptyHourAlert int
	// WriteConcurrency bounds the object writes in flight.
	WriteConcurrency int

	Metrics MetricNames
	// WorkspaceNodeLabel is the Node label naming the workspace a node belongs to.
	WorkspaceNodeLabel string
}

// MetricNames are the series the module reads, and their labels. Robust's aggregator read the
// first two and robust-api's window the third, each configurable there too.
type MetricNames struct {
	// GPUUtilization is the per-GPU utilization the exporter writes, read for the cluster,
	// workspace and node statistics and the node objects.
	GPUUtilization string
	// WorkloadGPUUtilization is GPUUtilization attributed to workloads by telemetry-gateway, read
	// for the namespace and workload statistics, the cache and the ended workloads.
	WorkloadGPUUtilization string
	// Window is the attributed series the workload objects are computed from.
	Window string

	NodeLabel              string
	GPULabel               string
	WorkloadUIDLabel       string
	WorkloadNamespaceLabel string
}

// DefaultConfig is the configuration of a deployment that sets nothing.
func DefaultConfig() Config {
	return Config{
		LeaseName:          "dataplane-api-statistics",
		WindowsConfigMap:   "gpu-utilization-windows",
		Interval:           5 * time.Minute,
		ObjectInterval:     time.Minute,
		SlowObjectInterval: 2 * time.Minute,
		SlowAbove:          500,
		Step:               time.Minute,
		DeleteAfter:        time.Hour,
		MaxBackfill:        7 * 24 * time.Hour,
		EmptyHourAlert:     3,
		WriteConcurrency:   8,
		Metrics: MetricNames{
			GPUUtilization:         "gpu_utilization",
			WorkloadGPUUtilization: "workload_gpu_utilization",
			Window:                 "workload_amd_gpu_gfx_activity",
			NodeLabel:              "node",
			GPULabel:               "gpu_id",
			WorkloadUIDLabel:       "workload_uid",
			WorkloadNamespaceLabel: "workload_namespace",
		},
		WorkspaceNodeLabel: "primus-safe.workspace.id",
	}
}

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNameRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Validate rejects a configuration the module would misread.
func (c Config) Validate() error {
	if c.Namespace == "" {
		return fmt.Errorf("statistics: the namespace is empty")
	}
	if c.LeaseName == "" || c.WindowsConfigMap == "" {
		return fmt.Errorf("statistics: the lease and the windows ConfigMap need names")
	}
	for name, d := range map[string]time.Duration{
		"interval": c.Interval, "object_interval": c.ObjectInterval, "slow_object_interval": c.SlowObjectInterval,
		"step": c.Step, "delete_after": c.DeleteAfter,
	} {
		if d <= 0 {
			return fmt.Errorf("statistics: %s must be positive", name)
		}
	}
	if c.Step%time.Second != 0 || time.Hour%c.Step != 0 {
		return fmt.Errorf("statistics: step %s must be whole seconds and divide an hour", c.Step)
	}
	if c.SlowAbove <= 0 || c.EmptyHourAlert <= 0 || c.WriteConcurrency <= 0 {
		return fmt.Errorf("statistics: slow_above, empty_hour_alert and write_concurrency must be positive")
	}
	m := c.Metrics
	for _, name := range []string{m.GPUUtilization, m.WorkloadGPUUtilization, m.Window} {
		if !metricNameRE.MatchString(name) {
			return fmt.Errorf("statistics: %q is not a metric name", name)
		}
	}
	for _, name := range []string{m.NodeLabel, m.GPULabel, m.WorkloadUIDLabel, m.WorkloadNamespaceLabel} {
		if !labelNameRE.MatchString(name) {
			return fmt.Errorf("statistics: %q is not a label name", name)
		}
	}
	return nil
}

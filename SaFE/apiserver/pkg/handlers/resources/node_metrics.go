/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
)

var nodeWindows = map[string]time.Duration{
	"15m": 15 * time.Minute, "1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour,
}

type nodeMeasurements struct {
	DriverCount      *int         `json:"driverCount,omitempty"`
	DriverObservedAt string       `json:"driverObservedAt,omitempty"`
	Metrics          []nodeSeries `json:"metrics,omitempty"`
}

type nodeSeries struct {
	Name   string       `json:"name"`
	Device string       `json:"device,omitempty"`
	Points [][2]float64 `json:"points"`
}

// Each expression is scoped to the resolved host. Aggregate away scrape labels
// before joining panels so the browser gets neither arbitrary series nor labels.
var nodePanels = []struct{ name, expr string }{
	{"gpuUtilization", `max by(address,gpu_id) (gpu_utilization{node=$host})`},
	{"gpuMemoryUsed", `max by(address,gpu_id) (gpu_vram_used_bytes{node=$host}) / 1073741824`},
	{"gpuTemperature", `max by(address,gpu_id) (gpu_temperature_junction_celsius{node=$host})`},
	{"gpuPower", `max by(address,gpu_id) (gpu_socket_power_watts{node=$host})`},
	{"cpuUtilization", `100 * (1 - avg(rate(node_cpu_seconds_total{node=$host,mode="idle"}[2m])))`},
	{"memoryUsed", `(max(node_memory_MemTotal_bytes{node=$host}) - max(node_memory_MemAvailable_bytes{node=$host})) / 1073741824`},
	{"networkRx", `sum(rate(node_network_receive_bytes_total{node=$host,device!="lo"}[2m])) * 8 / 1e6`},
	{"networkTx", `sum(rate(node_network_transmit_bytes_total{node=$host,device!="lo"}[2m])) * 8 / 1e6`},
	{"rdmaRx", `sum by(device) (rate(rdma_rx_bytes_total{node=$host}[2m])) * 8 / 1e9`},
	{"rdmaTx", `sum by(device) (rate(rdma_tx_bytes_total{node=$host}[2m])) * 8 / 1e9`},
	{"diskRead", `sum by(device) (rate(node_disk_read_bytes_total{node=$host,device=~"nvme[0-9]+n[0-9]+|sd[a-z]+"}[2m])) / 1048576`},
	{"diskWrite", `sum by(device) (rate(node_disk_written_bytes_total{node=$host,device=~"nvme[0-9]+n[0-9]+|sd[a-z]+"}[2m])) / 1048576`},
	{"driverCount", `max by(instance) (device_exporter_gpu_driver_count{node=$host})`},
	{"driverScan", `max by(instance) (device_exporter_gpu_driver_scan_timestamp_seconds{node=$host})`},
}

func nodeMetricQuery(host string) string {
	parts := make([]string, 0, len(nodePanels))
	for _, p := range nodePanels {
		expr := strings.ReplaceAll(p.expr, "$host", strconv.Quote(host))
		parts = append(parts, `label_replace(`+expr+`, "panel", "`+p.name+`", "__name__", ".*")`)
	}
	return strings.Join(parts, " or ")
}

// One query per page load, at most 241 points per series. Align the last
// evaluation with now so that even a 24h view gets a recent driver sample.
func readNodeMetrics(ctx context.Context, dp *dataplaneclient.Client, host string, window time.Duration, now time.Time) nodeMeasurements {
	params := url.Values{
		"query": {nodeMetricQuery(host)},
		"start": {strconv.FormatInt(now.Add(-window).Unix(), 10)},
		"end":   {strconv.FormatInt(now.Unix(), 10)},
		"step":  {strconv.Itoa(max(15, int(window.Seconds())/240))},
	}
	raw, err := dp.Do(ctx, http.MethodPost, "/prometheus/api/v1/query_range", nil,
		[]byte(params.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return nodeMeasurements{}
	}
	return decodeNodeMeasurements(raw, now)
}

func decodeNodeMeasurements(raw []byte, now time.Time) nodeMeasurements {
	var response struct {
		Status string
		Data   struct {
			Result []struct {
				Metric map[string]string
				Values [][2]any
			}
		}
	}
	if json.Unmarshal(raw, &response) != nil || response.Status != "success" {
		return nodeMeasurements{}
	}
	var result nodeMeasurements
	type observation struct {
		count, scan [2]float64
	}
	scans := make(map[string]observation)
	for _, row := range response.Data.Result {
		name := row.Metric["panel"]
		series := nodeSeries{Name: name, Device: row.Metric["address"]}
		if series.Device == "" {
			series.Device = row.Metric["gpu_id"]
		}
		if series.Device == "" {
			series.Device = row.Metric["device"]
		}
		for _, pair := range row.Values {
			ts, ok := pair[0].(float64)
			s, _ := pair[1].(string)
			value, err := strconv.ParseFloat(s, 64)
			if !ok || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			series.Points = append(series.Points, [2]float64{ts, value})
		}
		if len(series.Points) == 0 {
			continue
		}
		if name == "driverCount" || name == "driverScan" {
			instance := row.Metric["instance"]
			obs := scans[instance]
			last := series.Points[len(series.Points)-1]
			if name == "driverCount" {
				obs.count = last
			} else {
				obs.scan = last
			}
			scans[instance] = obs
			continue
		}
		result.Metrics = append(result.Metrics, series)
	}
	// A scrape can keep returning an old snapshot after a driver failure.
	// Use the scan time, not the query timestamp or the number of device rows.
	var latest int64
	for _, obs := range scans {
		t := int64(obs.scan[1])
		n := obs.count[1]
		if obs.count[0] != obs.scan[0] || t <= latest || t > now.Unix()+30 || n < 0 || n != math.Trunc(n) {
			continue
		}
		latest = t
		result.DriverObservedAt = time.Unix(t, 0).UTC().Format(time.RFC3339)
		if now.Unix()-t <= 180 {
			count := int(n)
			result.DriverCount = &count
		}
	}
	return result
}

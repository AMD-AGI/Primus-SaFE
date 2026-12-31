/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package promql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stalled = `max by (workload_id, workspace) (max_over_time(workload_gpu_utilization[30m])) < 1
	and on (workload_id, workspace) (max by (workload_id, workspace) (max_over_time(workload_gpu_utilization[1h] offset 30m)) > 20
	or max by (workload_id, workspace) (ALERTS{alertname="train-gpu-stalled", alertstate="firing"}))`

func TestLimitToKinds(t *testing.T) {
	got, found, err := LimitToKinds(stalled, []string{"RayJob", "PyTorchJob"})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, `(max(max_over_time(workload_gpu_utilization{workload_type=~"PyTorchJob|RayJob"}[30m])) by(workload_id,workspace) < 1) and on(workload_id,workspace) `+
		`((max(max_over_time(workload_gpu_utilization{workload_type=~"PyTorchJob|RayJob"}[1h] offset 30m)) by(workload_id,workspace) > 20) or `+
		`max(ALERTS{alertname="train-gpu-stalled",alertstate="firing"}) by(workload_id,workspace))`, got)
	again, _, err := LimitToKinds(`workload_x{a="b" or c="d"} / on (node) node_y`, []string{"Job"})
	require.NoError(t, err)
	assert.Equal(t, `workload_x{a="b",workload_type=~"Job" or c="d",workload_type=~"Job"} / on(node) node_y`, again)
	_, found, err = LimitToKinds(`up == 0`, []string{"Job"})
	require.NoError(t, err)
	assert.False(t, found)
	_, _, err = LimitToKinds(`up ==`, nil)
	assert.Error(t, err)
}

func TestMetricsAndLookback(t *testing.T) {
	names, err := Metrics(stalled + ` or up`)
	require.NoError(t, err)
	assert.Equal(t, []string{"up", "workload_gpu_utilization"}, names)
	for expr, want := range map[string]time.Duration{
		stalled: 90 * time.Minute, `up`: 0, `max_over_time((sum(rate(x[5m])))[1h:1m] offset 1h) > 0 and y[3h]`: 3 * time.Hour,
		`max_over_time((sum(rate(x[5m])))[4h:1m] offset 1h)`: 5*time.Hour + 5*time.Minute,
	} {
		got, err := Lookback(expr)
		require.NoError(t, err)
		assert.Equal(t, want, got, expr)
	}
}

func TestLacksLabel(t *testing.T) {
	for expr, want := range map[string]bool{
		`max by (node) (x) > 0`: false, `max by (pod) (x) > 0`: true, `max(x)`: true, `x > 0`: false, `max without (node) (x)`: true,
		`max by (node) (x) > 0 or max by (pod) (y) > 0`: true, `max by (node) (x) and on (node) max by (node, pod) (y)`: false,
		`0 < max by (node) (x)`: false, `abs(max by (pod) (x))`: false, `1`: true,
	} {
		got, err := LacksLabel(expr, "node")
		require.NoError(t, err)
		assert.Equal(t, want, got, expr)
	}
}

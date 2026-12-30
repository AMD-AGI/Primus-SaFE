/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func TestNodeGPUCapacityUnknownVersusZero(t *testing.T) {
	require.Nil(t, nodeGPUCapacity(nil))
	for _, count := range []int64{0, 8} {
		got := nodeGPUCapacity(corev1.ResourceList{common.AmdGpu: *resource.NewQuantity(count, resource.DecimalSI)})
		require.NotNil(t, got)
		require.Equal(t, count, *got)
	}
}

func TestNodeObservabilityValidatesRangeAndAccessBeforeQuery(t *testing.T) {
	f := newIsolatedFixture(t)
	node := genMockAdminNode("c1", ptOther, "flavor")
	require.NoError(t, f.cli.Create(t.Context(), node))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(common.UserId, isolatedUser)
	c.Set(common.Name, node.Name)
	c.Request = httptest.NewRequest("GET", "/?range=3d", nil)
	_, err := f.h.getNodeObservability(c)
	require.ErrorContains(t, err, "range must be")
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Set(common.UserId, isolatedUser)
	c.Set(common.Name, node.Name)
	c.Request = httptest.NewRequest("GET", "/?range=15m", nil)
	_, denied := f.h.getNode(c)
	require.Error(t, denied)
	_, err = f.h.getNodeObservability(c)
	require.EqualError(t, err, denied.Error())
}

func TestNodeMetricsPreferDeviceAddress(t *testing.T) {
	n := decodeNodeMeasurements([]byte(`{"status":"success","data":{"result":[
		{"metric":{"panel":"gpuPower","address":"0000:01:00.0","gpu_id":"0"},"values":[[990,"250"]]},
		{"metric":{"panel":"rdmaRx","device":"mlx5_0"},"values":[[990,"1"]]}
	]}}`), time.Unix(1000, 0))
	require.Len(t, n.Metrics, 2)
	require.Equal(t, "0000:01:00.0", n.Metrics[0].Device)
	require.Equal(t, "mlx5_0", n.Metrics[1].Device)
}

func TestNodeMetricsScopeAndScanFreshness(t *testing.T) {
	query := nodeMetricQuery("node-01")
	require.NotContains(t, query, "$host")
	require.Equal(t, strings.Count(query, "{"), strings.Count(query, `node="node-01"`))
	raw := []byte(`{"status":"success","data":{"result":[
		{"metric":{"panel":"gpuUtilization","gpu_id":"0"},"values":[[900,"NaN"],[960,"0"],[990,"25.2"]]},
		{"metric":{"panel":"driverScan","instance":"old"},"values":[[990,"985"]]},
		{"metric":{"panel":"driverCount","instance":"new"},"values":[[990,"0"]]},
		{"metric":{"panel":"driverScan","instance":"new"},"values":[[990,"980"]]}
	]}}`)
	got := decodeNodeMeasurements(raw, time.Unix(1000, 0))
	require.Equal(t, []nodeSeries{{Name: "gpuUtilization", Device: "0", Points: [][2]float64{{960, 0}, {990, 25.2}}}}, got.Metrics)
	require.NotNil(t, got.DriverCount)
	require.Zero(t, *got.DriverCount)
	require.Equal(t, time.Unix(980, 0).UTC().Format(time.RFC3339), got.DriverObservedAt)
	stale := decodeNodeMeasurements(raw, time.Unix(1200, 0))
	require.Nil(t, stale.DriverCount)
	require.Equal(t, got.DriverObservedAt, stale.DriverObservedAt)
	require.Empty(t, decodeNodeMeasurements([]byte(`{"status":"error"}`), time.Now()))
}

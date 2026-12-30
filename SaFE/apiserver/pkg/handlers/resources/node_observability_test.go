/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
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

func TestNodeObservabilityReadsAuthorizedHost(t *testing.T) {
	for _, tc := range []struct {
		name, user, failed string
	}{
		{"admin", ptAdmin, ""},
		{"member", ptMember, ""},
		{"no node", ptMember, "kubernetesNode"},
		{"no trends", ptMember, "metrics"},
		{"no scan", ptMember, "driverCount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIsolatedFixture(t)
			node := genMockAdminNode("c1", ptWorkspace, "flavor")
			node.Spec.Hostname = ptr.To("host-1")
			require.NoError(t, f.cli.Create(t.Context(), node))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				path := r.URL.Path
				if path == "/api/v1/nodes/host-1" {
					if tc.failed == "kubernetesNode" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					fmt.Fprint(w, `{"kind":"Node","apiVersion":"v1","spec":{"unschedulable":true},
						"status":{"capacity":{"amd.com/gpu":"8"},"allocatable":{"amd.com/gpu":"6"},
						"conditions":[{"type":"Ready","status":"False","message":"private"}]}}`)
					return
				}
				assert.Equal(t, http.MethodPost, r.Method)
				q := r.FormValue("query")
				assert.Contains(t, q, `node="host-1"`)
				assert.NotContains(t, q, "untrusted")
				switch {
				case strings.HasSuffix(path, "/prometheus/api/v1/query_range"):
					assert.Equal(t, "360", r.FormValue("step"))
					assert.Empty(t, r.FormValue("nocache"))
					assert.NotContains(t, q, "driverScan")
					if tc.failed == "metrics" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					fmt.Fprint(w, `{"status":"success","data":{"result":[{"metric":{"panel":"memoryUsed"},"values":[[100,"3.5"]]}]}}`)
				case strings.HasSuffix(path, "/prometheus/api/v1/query"):
					assert.Equal(t, "1", r.FormValue("nocache"))
					assert.Contains(t, q, "driverScan")
					assert.NotContains(t, q, "cpuUtilization")
					if tc.failed == "driverCount" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					fmt.Fprintf(w, `{"status":"success","data":{"result":[
						{"metric":{"panel":"driverCount","instance":"a"},"value":[%[1]s,"7"]},
						{"metric":{"panel":"driverScan","instance":"a"},"value":[%[1]s,"%[1]s"]}]}}`, r.FormValue("time"))
				default:
					t.Errorf("unexpected path: %s", path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
			require.NoError(t, err)
			f.h.clientManager = commonutils.NewObjectManager()
			f.h.clientManager.AddOrReplace("c1", k8sclient.NewClientFactoryWithOnlyClient(t.Context(), "c1", client))
			c := f.ginContext(t, tc.user, http.MethodGet, "")
			c.Request.URL.RawQuery = "range=24h&host=untrusted&cluster=untrusted&query=untrusted"
			c.Set(common.Name, node.Name)
			out, err := f.h.getNodeObservability(c)
			require.NoError(t, err)
			got := out.(*nodeObservability)
			if tc.failed != "" {
				require.Equal(t, []string{tc.failed}, got.Unavailable)
			} else {
				require.Empty(t, got.Unavailable)
			}
			if tc.failed != "kubernetesNode" {
				require.Equal(t, ptr.To(int64(8)), got.Capacity)
				require.Equal(t, ptr.To(true), got.Unschedulable)
				require.Len(t, got.Conditions, 1)
				require.Equal(t, tc.user == ptAdmin, got.Conditions[0].Message == "private")
			}
			if tc.failed != "metrics" {
				require.Equal(t, []nodeSeries{{Name: "memoryUsed", Points: [][2]float64{{100, 3.5}}}}, got.Metrics)
			}
			if tc.failed != "driverCount" {
				require.Equal(t, ptr.To(7), got.DriverCount)
			}
		})
	}
}

func TestNodeObservabilityMissingHostOrCluster(t *testing.T) {
	f := newIsolatedFixture(t)
	f.h.clientManager = commonutils.NewObjectManager()
	for host, missing := range map[string]string{"bad/host": "node", "host-1": "cluster"} {
		node := genMockAdminNode("c1", ptWorkspace, "flavor")
		node.Spec.Hostname = &host
		require.NoError(t, f.cli.Create(t.Context(), node))
		body := readNodeGPUResponse(t, f.h.GetNodeObservability, ptMember, node.Name, "/api/v1/nodes/"+node.Name+"/observability")
		require.JSONEq(t, fmt.Sprintf(`{"unavailable":[%q]}`, missing), body)
	}
	c := f.ginContext(t, ptMember, http.MethodGet, "")
	c.Set(common.Name, "missing-node")
	_, err := f.h.getNodeObservability(c)
	require.Error(t, err)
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
	query := nodeMetricQuery("node-01", nodePanels)
	require.NotContains(t, query, "$host")
	require.Equal(t, strings.Count(query, "{"), strings.Count(query, `node="node-01"`))
	for _, metric := range []string{"node_cpu_usage_seconds_total", "kube_node_status_capacity", "node_memory_working_set_bytes",
		"gpu_vram_used_bytes", "gpu_total_vram", "gpu_free_vram", "rdma_rx_bytes_total", "rdma_stat_rx_bytes", "rdma_stat_tx_bytes"} {
		require.Contains(t, query, metric)
	}
	raw := []byte(`{"status":"success","data":{"result":[
		{"metric":{"panel":"memoryUsed"},"values":[[990,"+Inf"]]},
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

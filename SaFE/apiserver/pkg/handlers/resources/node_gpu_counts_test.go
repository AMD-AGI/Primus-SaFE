/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/pointer"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func readNodeGPUResponse(t *testing.T, handler gin.HandlerFunc, user, node, path string) string {
	t.Helper()
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	c.Set(common.UserId, user)
	c.Set(common.Name, node)
	handler(c)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	return rsp.Body.String()
}

func TestGetNodeGPUCountsBeforeWorkloadFiltering(t *testing.T) {
	f := newIsolatedFixture(t)
	flavor := genMockNodeFlavor()
	require.NoError(t, f.cli.Create(t.Context(), flavor))
	// This node is unavailable, so its six reported GPUs and zero available GPUs
	// cannot be used to infer the number requested.
	node := genMockAdminNode("c1", ptWorkspace, flavor.Name)
	node.Status.Resources = genMockNodeResource(64, 1<<40, 6)
	require.NoError(t, f.cli.Create(t.Context(), node))

	mine := genMockWorkload("c1", ptWorkspace)
	mine.Spec.Resources = []v1.WorkloadResource{{
		Replica: 3, CPU: "750m", Memory: "1Gi", EphemeralStorage: "2Gi", GPUName: common.AmdGpu, GPU: "1",
	}}
	v1.SetLabel(mine, v1.UserIdLabel, isolatedUser)
	require.NoError(t, f.cli.Create(t.Context(), mine))
	mine.Status.Phase = v1.WorkloadRunning
	mine.Status.NodeUsage = []v1.NodePodUsage{
		{Node: node.Name, Active: map[string]int{"0": 2}},
		{Node: "elsewhere", Active: map[string]int{"0": 1}},
	}
	require.NoError(t, f.cli.Status().Update(t.Context(), mine))

	for _, workspace := range []string{ptWorkspace, ptOther} {
		other := genMockWorkload("c1", workspace)
		other.Name = "hidden-" + workspace
		other.Spec.Resources[0].GPU = "1"
		v1.SetLabel(other, v1.UserIdLabel, ptMember)
		v1.SetAnnotation(other, v1.UserNameAnnotation, ptMember)
		require.NoError(t, f.cli.Create(t.Context(), other))
		other.Status.Phase = v1.WorkloadRunning
		other.Status.Pods = []v1.WorkloadPod{{AdminNodeName: node.Name}, {AdminNodeName: node.Name, Phase: corev1.PodSucceeded}}
		require.NoError(t, f.cli.Status().Update(t.Context(), other))
	}

	for _, user := range []string{isolatedUser, ptMember} {
		body := readNodeGPUResponse(t, f.h.GetNode, user, node.Name, "/api/v1/nodes/"+node.Name)
		var detail view.GetNodeResponse
		require.NoError(t, json.Unmarshal([]byte(body), &detail))
		require.Equal(t, int64(6), detail.TotalResources[common.AmdGpu])
		require.Zero(t, detail.AvailResources[common.AmdGpu])
		require.Equal(t, pointer.Int64(8), detail.GPUCounts.Expected)
		require.Equal(t, pointer.Int64(4), detail.GPUCounts.Allocated)
		require.NotContains(t, body, "hidden-"+ptOther)
		if user == isolatedUser {
			require.NotContains(t, body, ptMember)
			require.Len(t, detail.Workloads, 1)
			require.Equal(t, mine.Name, detail.Workloads[0].Id)
			require.Equal(t, 2, detail.Workloads[0].PodCount)
			require.Equal(t, map[string]float64{
				"cpu": 1.5, "memory": 2 << 30, "ephemeral-storage": 4 << 30, common.AmdGpu: 2,
			}, detail.Workloads[0].Resources)
		} else {
			require.Len(t, detail.Workloads, 2)
			require.Equal(t, 3, detail.Workloads[0].PodCount+detail.Workloads[1].PodCount)
		}
	}

	list := readNodeGPUResponse(t, f.h.ListNode, isolatedUser, node.Name, "/api/v1/nodes?workspaceId="+ptWorkspace)
	require.Contains(t, list, mine.Name)
	require.NotContains(t, list, "hidden-")
	require.NotContains(t, list, `"gpuCounts"`)
	require.NotContains(t, list, `"resources"`)
	require.NotContains(t, list, `"podCount"`)
}

func TestGetNodeGPUCountsUnknownAndIdle(t *testing.T) {
	flavor := genMockNodeFlavor()
	flavor.Spec.Gpu = nil
	workspace := genMockWorkspace("c1", flavor.Name)
	missing := genMockAdminNode("c1", workspace.Name, "missing-flavor")
	cpu := genMockAdminNode("c1", workspace.Name, flavor.Name)
	unbound := genMockAdminNode("", "", "")
	h, user := newAdminHandlerWithObjects(workspace, flavor, missing, cpu, unbound)
	for _, node := range []*v1.Node{missing, cpu, unbound} {
		body := readNodeGPUResponse(t, h.GetNode, user.Name, node.Name, "/api/v1/nodes/"+node.Name)
		var detail struct {
			Counts json.RawMessage `json:"gpuCounts"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &detail))
		if node == unbound {
			require.JSONEq(t, `{}`, string(detail.Counts))
		} else {
			require.JSONEq(t, `{"allocated":0}`, string(detail.Counts))
		}
	}
}

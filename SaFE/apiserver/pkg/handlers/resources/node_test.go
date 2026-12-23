/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	testifyassert "github.com/stretchr/testify/assert"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

func genMockNodeFlavor() *v1.NodeFlavor {
	memQuantity, _ := resource.ParseQuantity("1024Gi")
	return &v1.NodeFlavor{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.NodeFlavorKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName("nodeFlavor"),
		},
		Spec: v1.NodeFlavorSpec{
			Cpu: v1.CpuChip{
				Product:  "AMD 9554",
				Quantity: *resource.NewQuantity(256, resource.DecimalSI),
			},
			Memory: memQuantity,
			Gpu: &v1.GpuChip{
				ResourceName: common.AmdGpu,
				Product:      "MI300X",
				Quantity:     *resource.NewQuantity(8, resource.DecimalSI),
			},
		},
	}
}

func genMockAdminNode(clusterId, workspaceId, nodeFlavorId string) *v1.Node {
	result := &v1.Node{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.NodeKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName("node"),
			Labels: map[string]string{
				v1.DisplayNameLabel:  "node",
				v1.NodeFlavorIdLabel: nodeFlavorId,
			},
		},
		Spec: v1.NodeSpec{
			Cluster: pointer.String(clusterId),
			NodeFlavor: &corev1.ObjectReference{
				Name:      nodeFlavorId,
				Namespace: common.PrimusSafeNamespace,
			},
		},
	}
	if clusterId != "" {
		result.Spec.Cluster = pointer.String(clusterId)
		metav1.SetMetaDataLabel(&result.ObjectMeta, v1.ClusterIdLabel, clusterId)
	}
	if workspaceId != "" {
		result.Spec.Workspace = pointer.String(workspaceId)
		metav1.SetMetaDataLabel(&result.ObjectMeta, v1.WorkspaceIdLabel, workspaceId)
	}
	return result
}

func genMockNodeResource(cpu, mem, gpu int64) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(cpu, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(mem, resource.BinarySI),
		common.AmdGpu:         *resource.NewQuantity(gpu, resource.DecimalSI),
	}
}

func TestListNodes(t *testing.T) {
	clusterId := "test-cluster"
	nodeFlavorId := "test-nodeflavor"
	workspace := genMockWorkspace(clusterId, nodeFlavorId)
	adminNode1 := genMockAdminNode(clusterId, workspace.Name, nodeFlavorId)
	adminNode2 := genMockAdminNode(clusterId, workspace.Name, nodeFlavorId)
	adminNode1.Name = "node1"
	adminNode1.Status.Resources = genMockNodeResource(64, 2*1024*1024*1024, 8)
	adminNode2.Name = "node2"
	adminNode2.Status.Resources = adminNode1.Status.Resources
	// Mark both nodes ready/managed so they are available and contribute their
	// available resources (an abnormal node reports zero available).
	for _, n := range []*v1.Node{adminNode1, adminNode2} {
		n.Status.MachineStatus.Phase = v1.NodeReady
		n.Status.ClusterStatus.Phase = v1.NodeManaged
	}
	workload1 := genMockWorkload(clusterId, workspace.Name)
	workload2 := genMockWorkload(clusterId, workspace.Name)
	workload1.Status.Pods = []v1.WorkloadPod{{
		AdminNodeName: adminNode1.Name,
	}}
	workload2.Status.Pods = []v1.WorkloadPod{{
		AdminNodeName: adminNode1.Name,
	}, {
		AdminNodeName: adminNode2.Name,
	}}
	user := genMockUser()
	role := genMockRole()
	fakeClient := fake.NewClientBuilder().WithObjects(workspace, workload1, workload2, adminNode1, adminNode2, user, role).
		WithStatusSubresource(workload1, workload2).WithScheme(scheme.Scheme).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/v1/nodes?clusterId=%s&workspaceId=%s", clusterId, workspace.Name), nil)
	h.ListNode(c)
	assert.Equal(t, rsp.Code, http.StatusOK)

	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2)
	sort.Slice(result.Items, func(i, j int) bool {
		return result.Items[i].NodeId < result.Items[j].NodeId
	})

	assert.Equal(t, result.Items[0].NodeId, adminNode1.Name)
	assert.Equal(t, result.Items[0].ClusterId, clusterId)
	assert.Equal(t, result.Items[0].Workspace.Id, workspace.Name)
	assert.Equal(t, result.Items[0].TotalResources["cpu"], int64(64))
	assert.Equal(t, result.Items[0].TotalResources["memory"], int64(2*1024*1024*1024))
	assert.Equal(t, result.Items[0].TotalResources[common.AmdGpu], int64(8))
	assert.Equal(t, result.Items[0].AvailResources["cpu"], int64(32))
	assert.Equal(t, result.Items[0].AvailResources["memory"], int64(0))
	assert.Equal(t, result.Items[0].AvailResources[common.AmdGpu], int64(0))
	assert.Equal(t, len(result.Items[0].Workloads), 2)

	assert.Equal(t, result.Items[1].NodeId, adminNode2.Name)
	assert.Equal(t, result.Items[1].ClusterId, clusterId)
	assert.Equal(t, result.Items[1].Workspace.Id, workspace.Name)
	assert.Equal(t, result.Items[1].TotalResources["cpu"], int64(64))
	assert.Equal(t, result.Items[1].TotalResources["memory"], int64(2*1024*1024*1024))
	assert.Equal(t, result.Items[1].TotalResources[common.AmdGpu], int64(8))
	assert.Equal(t, result.Items[1].AvailResources["cpu"], int64(48))
	assert.Equal(t, result.Items[1].AvailResources["memory"], int64(1*1024*1024*1024))
	assert.Equal(t, result.Items[1].AvailResources[common.AmdGpu], int64(4))
	assert.Equal(t, len(result.Items[1].Workloads), 1)
	assert.Equal(t, result.Items[1].Workloads[0].Id, workload2.Name)
}

func TestListNodesSortsAvailableResourceBeforePagination(t *testing.T) {
	clusterId := "test-cluster"
	nodeFlavorId := "test-nodeflavor"
	workspace := genMockWorkspace(clusterId, nodeFlavorId)
	user := genMockUser()
	role := genMockRole()

	low := genAvailableNode("node-a-low", clusterId, workspace.Name, nodeFlavorId, genMockNodeResource(64, 2*1024*1024*1024, 1))
	high := genAvailableNode("node-b-high", clusterId, workspace.Name, nodeFlavorId, genMockNodeResource(64, 2*1024*1024*1024, 8))
	mid := genAvailableNode("node-c-mid", clusterId, workspace.Name, nodeFlavorId, genMockNodeResource(64, 2*1024*1024*1024, 4))

	fakeClient := fake.NewClientBuilder().WithObjects(workspace, low, high, mid, user, role).
		WithScheme(scheme.Scheme).Build()
	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/v1/nodes?workspaceId=%s&sortBy=%s&order=desc&limit=2&offset=0", workspace.Name, common.AmdGpu), nil)
	h.ListNode(c)
	assert.Equal(t, rsp.Code, http.StatusOK)

	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 3)
	assert.Equal(t, len(result.Items), 2)
	assert.Equal(t, result.Items[0].NodeId, high.Name)
	assert.Equal(t, result.Items[1].NodeId, mid.Name)
}

func TestSortNodesByNameDescending(t *testing.T) {
	h := Handler{}
	nodes := []*v1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-c"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}},
	}
	err := h.sortNodes(context.Background(), &view.ListNodeRequest{SortBy: "nodeId", Order: "desc"}, nodes, nil)
	assert.NilError(t, err)
	assert.Equal(t, nodes[0].Name, "node-c")
	assert.Equal(t, nodes[1].Name, "node-b")
	assert.Equal(t, nodes[2].Name, "node-a")
}

func TestSortNodesByAvailableResourceBranches(t *testing.T) {
	clusterId := "test-cluster"
	nodeFlavorId := "test-nodeflavor"
	workspace := genMockWorkspace(clusterId, nodeFlavorId)
	user := genMockUser()
	role := genMockRole()

	usedNode := genAvailableNode("node-used", clusterId, workspace.Name, nodeFlavorId, genMockNodeResource(64, 2*1024*1024*1024, 8))
	freeNode := genAvailableNode("node-free", clusterId, workspace.Name, nodeFlavorId, genMockNodeResource(64, 2*1024*1024*1024, 6))
	blockedNode := genAvailableNode("node-blocked", clusterId, workspace.Name, "other-flavor", genMockNodeResource(64, 2*1024*1024*1024, 100))
	workload := genMockWorkload(clusterId, workspace.Name)
	workload.Status.Pods = []v1.WorkloadPod{{AdminNodeName: usedNode.Name}}

	fakeClient := fake.NewClientBuilder().WithObjects(workspace, usedNode, freeNode, blockedNode, workload, user, role).
		WithStatusSubresource(workload).WithScheme(scheme.Scheme).Build()
	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	nodes := []*v1.Node{usedNode, freeNode, blockedNode}

	err := h.sortNodes(context.Background(), &view.ListNodeRequest{
		WorkspaceId: pointer.String(workspace.Name),
		SortBy:      string(common.AmdGpu),
		Order:       "ascending",
	}, nodes, nil)
	assert.NilError(t, err)
	assert.Equal(t, nodes[0].Name, blockedNode.Name)
	assert.Equal(t, nodes[2].Name, usedNode.Name)
}

func TestPatchNode(t *testing.T) {
	clusterId := "test-cluster"
	nodeFlavor := genMockNodeFlavor()
	user := genMockUser()
	role := genMockRole()
	adminNode := genMockAdminNode(clusterId, "", "test-node-flavor")
	adminNode.Labels["key1"] = "val1"
	fakeClient := fake.NewClientBuilder().WithObjects(nodeFlavor, adminNode, user, role).WithScheme(scheme.Scheme).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	body := &view.PatchNodeRequest{
		Labels: &map[string]string{
			"key2": "val2",
		},
		Taints: &[]corev1.Taint{{
			Key:    "key1",
			Effect: corev1.TaintEffectNoSchedule,
		}},
		FlavorId: &nodeFlavor.Name,
	}
	c.Request = httptest.NewRequest(http.MethodPatch,
		fmt.Sprintf("/api/v1/nodes/%s", adminNode.Name),
		strings.NewReader(string(jsonutils.MarshalSilently(body))))
	c.Set(common.Name, adminNode.Name)
	h.PatchNode(c)
	assert.Equal(t, rsp.Code, http.StatusOK)
	time.Sleep(time.Millisecond * 200)

	node2, err := h.getAdminNode(context.Background(), adminNode.Name)
	assert.NilError(t, err)
	assert.Equal(t, node2.Labels["key1"], "")
	assert.Equal(t, node2.Labels["key2"], "val2")
	assert.Equal(t, node2.Spec.NodeFlavor.Name, nodeFlavor.Name)
	assert.Equal(t, len(node2.Spec.Taints), 1)
	assert.Equal(t, node2.Spec.Taints[0].Key, commonfaults.GenerateTaintKey("key1"))

	actions := v1.GetNodeLabelAction(node2)
	actionMap := make(map[string]string)
	err = json.Unmarshal([]byte(actions), &actionMap)
	assert.NilError(t, err)
	val, ok := actionMap["key1"]
	assert.Equal(t, ok, true)
	assert.Equal(t, val, v1.NodeActionRemove)
	val, ok = actionMap["key2"]
	assert.Equal(t, ok, true)
	assert.Equal(t, val, v1.NodeActionAdd)
	val, ok = actionMap[v1.NodeFlavorIdLabel]
	assert.Equal(t, ok, true)
	assert.Equal(t, val, v1.NodeActionAdd)
}

func TestParseListNodeQuery(t *testing.T) {
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?workspaceId=", nil)
	query, err := parseListNodeQuery(c)
	assert.NilError(t, err)
	assert.Equal(t, query.WorkspaceId == nil, false)
	assert.Equal(t, *query.WorkspaceId, "")

	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	query, err = parseListNodeQuery(c)
	assert.NilError(t, err)
	assert.Equal(t, query.WorkspaceId == nil, true)

	c, _ = gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?sortBy=not-a-resource", nil)
	_, err = parseListNodeQuery(c)
	assert.Assert(t, err != nil)
}

func TestBuildNodeLabelSelector(t *testing.T) {
	query := view.ListNodeRequest{}
	selector, _ := buildNodeLabelSelector(&query)
	assert.Equal(t, selector.Empty(), true)

	cluster := "cl"
	query.ClusterId = &cluster
	selector, _ = buildNodeLabelSelector(&query)
	assert.Equal(t, selector.Matches(labels.Set{v1.ClusterIdLabel: "cl"}), true)

	query.WorkspaceId = pointer.String("workspace")
	selector, _ = buildNodeLabelSelector(&query)
	assert.Equal(t, selector.Matches(labels.Set{v1.WorkspaceIdLabel: "workspace", v1.ClusterIdLabel: "cl"}), true)

	query.WorkspaceId = pointer.String("")
	selector, _ = buildNodeLabelSelector(&query)
	assert.Equal(t, selector.String(), fmt.Sprintf("%s=%s,!%s", v1.ClusterIdLabel, "cl", v1.WorkspaceIdLabel))
}

func genMockNodeWithPhase(clusterID string, phase v1.NodePhase, isMachineReady bool) *v1.Node {
	node := &v1.Node{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.NodeKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName("node"),
			Labels: map[string]string{
				v1.ClusterIdLabel: clusterID,
			},
		},
		Spec: v1.NodeSpec{
			Cluster: pointer.String(clusterID),
		},
		Status: v1.NodeStatus{
			ClusterStatus: v1.NodeClusterStatus{
				Phase: phase,
			},
		},
	}
	if isMachineReady {
		node.Status.MachineStatus.Phase = v1.NodeReady
	}
	return node
}

func getTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = corev1.AddToScheme(s)
	return s
}

func TestRetryNodes_SingleNode(t *testing.T) {
	clusterID := "test-cluster"
	user := genMockUser()
	role := genMockRole()
	node := genMockNodeWithPhase(clusterID, v1.NodeManagedFailed, true)

	fakeClient := fake.NewClientBuilder().
		WithObjects(node, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)

	reqBody := fmt.Sprintf(`{"nodeIds": ["%s"]}`, node.Name)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/nodes/retry", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	h.RetryNodes(c)

	assert.Equal(t, rsp.Code, http.StatusOK)

	result := &view.RetryNodesResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 1)
	assert.Equal(t, result.SuccessCount, 1)
	assert.Equal(t, len(result.SuccessNodes), 1)
	assert.Equal(t, result.SuccessNodes[0].NodeId, node.Name)
}

func TestRetryNodes_BatchNodes(t *testing.T) {
	clusterID := "test-cluster"
	user := genMockUser()
	role := genMockRole()
	node1 := genMockNodeWithPhase(clusterID, v1.NodeManagedFailed, true)
	node1.Name = "node-1"
	node2 := genMockNodeWithPhase(clusterID, v1.NodeUnmanagedFailed, true)
	node2.Name = "node-2"

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, node2, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)

	reqBody := `{"nodeIds": ["node-1", "node-2"]}`
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/nodes/retry", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	h.RetryNodes(c)

	assert.Equal(t, rsp.Code, http.StatusOK)

	result := &view.RetryNodesResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2)
	assert.Equal(t, result.SuccessCount, 2)
	assert.Equal(t, len(result.SuccessNodes), 2)
}

func TestRetryNodes_EmptyNodeIds(t *testing.T) {
	user := genMockUser()
	role := genMockRole()

	fakeClient := fake.NewClientBuilder().
		WithObjects(user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)

	reqBody := `{"nodeIds": []}`
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/nodes/retry", strings.NewReader(reqBody))
	c.Request.Header.Set("Content-Type", "application/json")

	h.RetryNodes(c)

	assert.Equal(t, rsp.Code, http.StatusBadRequest)
	assert.Assert(t, strings.Contains(rsp.Body.String(), "nodeIds cannot be empty"))
}

func genMockAdminNodeWithIP(name, clusterId, workspaceId, privateIP string) *v1.Node {
	result := &v1.Node{
		TypeMeta: metav1.TypeMeta{
			Kind:       v1.NodeKind,
			APIVersion: v1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1.DisplayNameLabel: name,
			},
		},
		Spec: v1.NodeSpec{
			PrivateIP: privateIP,
		},
	}
	if clusterId != "" {
		result.Spec.Cluster = pointer.String(clusterId)
		metav1.SetMetaDataLabel(&result.ObjectMeta, v1.ClusterIdLabel, clusterId)
	}
	if workspaceId != "" {
		result.Spec.Workspace = pointer.String(workspaceId)
		metav1.SetMetaDataLabel(&result.ObjectMeta, v1.WorkspaceIdLabel, workspaceId)
	}
	return result
}

func TestListNodes_SearchByName(t *testing.T) {
	clusterId := "test-cluster"
	user := genMockUser()
	role := genMockRole()

	// Create nodes with different names
	node1 := genMockAdminNodeWithIP("gpu-node-001", clusterId, "", "192.168.1.100")
	node2 := genMockAdminNodeWithIP("gpu-node-002", clusterId, "", "192.168.1.101")
	node3 := genMockAdminNodeWithIP("cpu-server-001", clusterId, "", "10.0.0.50")

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, node2, node3, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	// Test search by name (partial match)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?search=gpu-node", nil)

	h.ListNode(c)

	assert.Equal(t, rsp.Code, http.StatusOK)
	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2) // Should match gpu-node-001 and gpu-node-002
}

// The workspace filter answers on the claim. Both halves of it: a node the workspace has
// released does not appear under it, and a node it has just taken does not appear as
// unassigned -- the second being the answer an operator acts on, by handing out a machine
// that is not free any more.
func TestListNodes_WorkspaceFilterFollowsTheClaim(t *testing.T) {
	clusterId := "test-cluster"
	user := genMockUser()
	role := genMockRole()

	held := genMockAdminNodeWithIP("node-held", clusterId, "ws-1", "10.0.0.1")
	held.Spec.Workspace = pointer.String("ws-1")
	// Label still says ws-1, claim has moved on.
	moved := genMockAdminNodeWithIP("node-moved", clusterId, "ws-1", "10.0.0.2")
	moved.Spec.Workspace = pointer.String("ws-2")
	// Claimed by ws-1, label not written yet: not unassigned, whatever the label says.
	claimed := genMockAdminNodeWithIP("node-claimed", clusterId, "", "10.0.0.3")
	claimed.Spec.Workspace = pointer.String("ws-1")
	free := genMockAdminNodeWithIP("node-free", clusterId, "", "10.0.0.4")

	fakeClient := fake.NewClientBuilder().WithObjects(held, moved, claimed, free, user, role).
		WithScheme(getTestScheme()).Build()
	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	list := func(query string) *view.ListNodeResponse {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Set(common.UserId, user.Name)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?"+query, nil)
		h.ListNode(c)
		assert.Equal(t, rsp.Code, http.StatusOK)
		result := &view.ListNodeResponse{}
		assert.NilError(t, json.Unmarshal(rsp.Body.Bytes(), &result))
		return result
	}

	held1 := list("workspaceId=ws-1")
	assert.Equal(t, held1.TotalCount, 1)
	assert.Equal(t, held1.Items[0].NodeId, "node-held")

	unassigned := list("workspaceId=")
	assert.Equal(t, unassigned.TotalCount, 1)
	assert.Equal(t, unassigned.Items[0].NodeId, "node-free")
}

func TestListNodes_SearchByIP(t *testing.T) {
	clusterId := "test-cluster"
	user := genMockUser()
	role := genMockRole()

	// Create nodes with different IPs
	node1 := genMockAdminNodeWithIP("node-1", clusterId, "", "192.168.1.100")
	node2 := genMockAdminNodeWithIP("node-2", clusterId, "", "192.168.1.101")
	node3 := genMockAdminNodeWithIP("node-3", clusterId, "", "10.0.0.50")

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, node2, node3, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	// Test search by IP (partial match)
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?search=192.168", nil)

	h.ListNode(c)

	assert.Equal(t, rsp.Code, http.StatusOK)
	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2) // Should match 192.168.1.100 and 192.168.1.101
}

func TestListNodes_SearchCaseInsensitive(t *testing.T) {
	clusterId := "test-cluster"
	user := genMockUser()
	role := genMockRole()

	node1 := genMockAdminNodeWithIP("GPU-Node-Upper", clusterId, "", "192.168.1.100")
	node2 := genMockAdminNodeWithIP("gpu-node-lower", clusterId, "", "192.168.1.101")

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, node2, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	// Test case-insensitive search
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?search=GPU-NODE", nil)

	h.ListNode(c)

	assert.Equal(t, rsp.Code, http.StatusOK)
	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2) // Should match both (case-insensitive)
}

func TestListNodes_SearchNoMatch(t *testing.T) {
	clusterId := "test-cluster"
	user := genMockUser()
	role := genMockRole()

	node1 := genMockAdminNodeWithIP("node-1", clusterId, "", "192.168.1.100")

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	// Test search with no matches
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?search=nonexistent", nil)

	h.ListNode(c)

	assert.Equal(t, rsp.Code, http.StatusOK)
	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 0)
}

func TestListNodes_SearchCombinedWithOtherFilters(t *testing.T) {
	cluster1 := "cluster-1"
	cluster2 := "cluster-2"
	user := genMockUser()
	role := genMockRole()

	// Nodes in cluster-1
	node1 := genMockAdminNodeWithIP("gpu-node-001", cluster1, "", "192.168.1.100")
	node2 := genMockAdminNodeWithIP("gpu-node-002", cluster1, "", "192.168.1.101")
	// Node in cluster-2
	node3 := genMockAdminNodeWithIP("gpu-node-003", cluster2, "", "192.168.1.102")

	fakeClient := fake.NewClientBuilder().
		WithObjects(node1, node2, node3, user, role).
		WithScheme(getTestScheme()).Build()

	h := Handler{Client: fakeClient, accessController: authority.NewAccessController(fakeClient)}

	// Test search combined with clusterId filter
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Set(common.UserId, user.Name)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/nodes?search=gpu-node&clusterId=cluster-1", nil)

	h.ListNode(c)

	assert.Equal(t, rsp.Code, http.StatusOK)
	result := &view.ListNodeResponse{}
	err := json.Unmarshal(rsp.Body.Bytes(), &result)
	assert.NilError(t, err)
	assert.Equal(t, result.TotalCount, 2) // Only gpu-node-001 and gpu-node-002 in cluster-1
}

// genAvailableNode builds a ready + managed (i.e. available) node bound to the
// given workspace/flavor with the provided status resources.
func genAvailableNode(name, clusterId, workspaceId, flavorId string, res corev1.ResourceList) *v1.Node {
	n := genMockAdminNode(clusterId, workspaceId, flavorId)
	n.Name = name
	n.Status.Resources = res
	n.Status.MachineStatus.Phase = v1.NodeReady
	n.Status.ClusterStatus.Phase = v1.NodeManaged
	return n
}

func TestNodeContributesAvailable(t *testing.T) {
	clusterId := "c1"
	wsId := "ws1"
	flavor := "f1"
	available := genAvailableNode("n1", clusterId, wsId, flavor, genMockNodeResource(8, 1<<30, 4))

	// Available node whose flavor matches the workspace flavor contributes.
	assert.Equal(t, true, nodeContributesAvailable(available, flavor))
	// Available node whose flavor differs from the workspace flavor does not.
	assert.Equal(t, false, nodeContributesAvailable(available, "other-flavor"))
	// Unknown workspace flavor falls back to availability only.
	assert.Equal(t, true, nodeContributesAvailable(available, ""))

	// Abnormal node (machine not ready) does not contribute even if flavor matches.
	notReady := genAvailableNode("n2", clusterId, wsId, flavor, genMockNodeResource(8, 1<<30, 4))
	notReady.Status.MachineStatus.Phase = ""
	assert.Equal(t, false, nodeContributesAvailable(notReady, flavor))

	// Abnormal node (not managed) does not contribute.
	notManaged := genAvailableNode("n3", clusterId, wsId, flavor, genMockNodeResource(8, 1<<30, 4))
	notManaged.Status.ClusterStatus.Phase = ""
	assert.Equal(t, false, nodeContributesAvailable(notManaged, flavor))
}

func TestCvtToNodeResponseItemZerosWhenNotContributing(t *testing.T) {
	node := genAvailableNode("n1", "c1", "ws1", "f1", genMockNodeResource(64, 2*1024*1024*1024, 8))

	// Contributing node reports allocatable minus in-use (reserve is 0 in tests).
	item := cvtToNodeResponseItem(node, nil, true)
	assert.Equal(t, item.AvailResources["cpu"], int64(64))
	assert.Equal(t, item.AvailResources[common.AmdGpu], int64(8))

	// Non-contributing (abnormal / flavor-mismatched) node reports zero, never
	// negative, while totalResources is unchanged.
	item = cvtToNodeResponseItem(node, nil, false)
	assert.Equal(t, item.TotalResources["cpu"], int64(64))
	assert.Equal(t, item.AvailResources["cpu"], int64(0))
	assert.Equal(t, item.AvailResources[common.AmdGpu], int64(0))
}

// Capacity follows the claim, like the replica count does. syncWorkspace counts this
// workspace's nodes on Node.Spec.Workspace, and a quota summed over the label instead would
// keep crediting a released node's machines to the old workspace for as long as the label
// took to catch up -- a workspace whose own status and own quota disagree.
func TestGetWorkspaceAvailQuotaIgnoresANodeTheWorkspaceNoLongerHolds(t *testing.T) {
	clusterId := "test-cluster"
	flavor := "test-flavor"
	workspace := genMockWorkspace(clusterId, flavor)
	wsName := workspace.Name

	mine := genAvailableNode("node-mine", clusterId, wsName, flavor, genMockNodeResource(64, 2*1024*1024*1024, 8))
	// Released to another workspace. Only the label has yet to catch up, which is the whole
	// window this filter exists for.
	moved := genAvailableNode("node-moved", clusterId, wsName, flavor, genMockNodeResource(64, 2*1024*1024*1024, 8))
	moved.Spec.Workspace = pointer.String("someone-else")

	fakeClient := fake.NewClientBuilder().WithObjects(workspace, mine, moved).
		WithScheme(scheme.Scheme).Build()
	h := Handler{Client: fakeClient}

	avail, err := h.getWorkspaceAvailQuota(context.Background(), workspace)
	assert.NilError(t, err)
	// One node's worth, not two.
	cpu := avail[corev1.ResourceCPU]
	gpu := avail[common.AmdGpu]
	assert.Equal(t, int64(64), cpu.Value())
	assert.Equal(t, int64(8), gpu.Value())
}

func TestGetWorkspaceAvailQuota(t *testing.T) {
	clusterId := "test-cluster"
	flavor := "test-flavor"
	workspace := genMockWorkspace(clusterId, flavor)
	wsName := workspace.Name

	// nodeA: available + flavor match, lightly used -> contributes positive avail.
	nodeA := genAvailableNode("node-a", clusterId, wsName, flavor, genMockNodeResource(64, 2*1024*1024*1024, 8))
	// nodeB: available + flavor match, over-committed -> clamps to 0 (not negative).
	nodeB := genAvailableNode("node-b", clusterId, wsName, flavor, genMockNodeResource(8, 1*1024*1024*1024, 4))
	// nodeC: flavor match but abnormal (machine not ready) -> excluded.
	nodeC := genAvailableNode("node-c", clusterId, wsName, flavor, genMockNodeResource(64, 2*1024*1024*1024, 8))
	nodeC.Status.MachineStatus.Phase = ""
	// nodeD: available but flavor mismatch -> excluded.
	nodeD := genAvailableNode("node-d", clusterId, wsName, "other-flavor", genMockNodeResource(64, 2*1024*1024*1024, 8))

	// One running pod per used node (per-pod request = cpu 16, gpu 4, mem 1Gi).
	wlA := genMockWorkload(clusterId, wsName)
	wlA.Status.Pods = []v1.WorkloadPod{{AdminNodeName: nodeA.Name}}
	wlB := genMockWorkload(clusterId, wsName)
	wlB.Status.Pods = []v1.WorkloadPod{{AdminNodeName: nodeB.Name}}

	fakeClient := fake.NewClientBuilder().
		WithObjects(workspace, nodeA, nodeB, nodeC, nodeD, wlA, wlB).
		WithStatusSubresource(wlA, wlB).
		WithScheme(scheme.Scheme).Build()
	h := Handler{Client: fakeClient}

	avail, err := h.getWorkspaceAvailQuota(context.Background(), workspace)
	assert.NilError(t, err)

	// nodeA: cpu 64-16=48, gpu 8-4=4, mem 2Gi-1Gi=1Gi.
	// nodeB: cpu 8-16<0 -> 0, gpu 4-4=0, mem 1Gi-1Gi=0.
	// nodeC (abnormal) and nodeD (flavor mismatch) excluded.
	cpu := avail[corev1.ResourceCPU]
	gpu := avail[common.AmdGpu]
	mem := avail[corev1.ResourceMemory]
	assert.Equal(t, int64(48), cpu.Value())
	assert.Equal(t, int64(4), gpu.Value())
	assert.Equal(t, int64(1*1024*1024*1024), mem.Value())
}

// An external workspace's capacity is its budget and its nodes are sized to the Pods on
// them, so the available quota is the budget minus what runs, whatever the nodes look like.
func TestGetWorkspaceAvailQuotaExternalIsBudgetMinusUsed(t *testing.T) {
	const clusterId, flavor = "test-cluster", "vk-mi355x"
	budget := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100"),
		corev1.ResourceMemory: resource.MustParse("100Gi"),
		common.AmdGpu:         resource.MustParse("16"),
	}
	tests := []struct {
		name    string
		running int
		wantGpu int64
		wantCpu int64
	}{
		{name: "nothing running leaves the whole budget", running: 0, wantGpu: 16, wantCpu: 100},
		{name: "running Pods are subtracted", running: 2, wantGpu: 8, wantCpu: 68},
		{name: "overuse clamps to zero", running: 5, wantGpu: 0, wantCpu: 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := genMockWorkspace(clusterId, flavor)
			ws.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
			ws.Status.TotalResources = budget
			objs := []client.Object{ws}
			var wls []client.Object
			for i := 0; i < tt.running; i++ {
				// Every node is a different size, none of them the flavor's.
				node := genAvailableNode(fmt.Sprintf("vk-%d", i), clusterId, ws.Name, flavor,
					genMockNodeResource(int64(8*(i+1)), 1<<30, int64(i+1)))
				wl := genMockWorkload(clusterId, ws.Name)
				wl.Status.Pods = []v1.WorkloadPod{{AdminNodeName: node.Name}}
				objs = append(objs, node)
				wls = append(wls, wl)
			}
			fakeClient := fake.NewClientBuilder().WithObjects(append(objs, wls...)...).
				WithStatusSubresource(wls...).WithScheme(scheme.Scheme).Build()
			h := Handler{Client: fakeClient}

			avail, err := h.getWorkspaceAvailQuota(context.Background(), ws)
			assert.NilError(t, err)
			gpu, cpu := avail[common.AmdGpu], avail[corev1.ResourceCPU]
			assert.Equal(t, tt.wantGpu, gpu.Value())
			assert.Equal(t, tt.wantCpu, cpu.Value())
		})
	}
}

// --- merged from node_delete_test.go ---

func TestExportNodeToCSV(t *testing.T) {
	nodes := &view.ListNodeResponse{
		Items: []view.NodeResponseItem{
			{
				NodeBriefResponseItem: view.NodeBriefResponseItem{
					NodeId:     "node-1",
					InternalIP: "10.0.0.1",
					Available:  true,
				},
				ClusterId:      "c1",
				Phase:          "Ready",
				AvailResources: view.ResourceList{"amd.com/gpu": 4, "cpu": 64},
				TotalResources: view.ResourceList{"amd.com/gpu": 8, "cpu": 128},
				IsControlPlane: false,
			},
		},
	}
	var buf bytes.Buffer
	err := ExportNodeToCSV(nodes, &buf)
	testifyassert.NoError(t, err)
	out := buf.String()
	testifyassert.Contains(t, out, "node-1")
	testifyassert.Contains(t, out, "internalIP")
	testifyassert.Contains(t, out, "4/8")
}

func TestDeleteNodeHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("node not found", func(t *testing.T) {
		h, user := newAdminHandlerWithObjects()
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "missing")
		h.DeleteNode(c)
		testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
	})

	t.Run("successful delete of unbound node", func(t *testing.T) {
		h, user := newAdminHandlerWithObjects(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-free"}})
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "node-free")
		h.DeleteNode(c)
		assert.Equal(t, http.StatusOK, rsp.Code)
	})

	t.Run("node bound to cluster cannot be deleted without force", func(t *testing.T) {
		cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "node-bound",
			Labels: map[string]string{v1.ClusterIdLabel: "c1"},
		}}
		h, user := newAdminHandlerWithObjects(cluster, node)
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "node-bound")
		h.DeleteNode(c)
		testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
	})
}

func TestCreateNodeHandlerValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects()

	// Missing required fields -> bad request via validateCreateNodeRequest.
	body, _ := json.Marshal(view.CreateNodeRequest{})
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	h.CreateNode(c)
	testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
}

// --- merged from node_helpers_test.go ---

func TestValidateCreateNodeRequest(t *testing.T) {
	// Missing flavorId.
	testifyassert.Error(t, validateCreateNodeRequest(&view.CreateNodeRequest{}))
	// Missing privateIP.
	testifyassert.Error(t, validateCreateNodeRequest(&view.CreateNodeRequest{FlavorId: "f1"}))
	// Missing sshSecretId.
	testifyassert.Error(t, validateCreateNodeRequest(&view.CreateNodeRequest{FlavorId: "f1", PrivateIP: "1.2.3.4"}))
	// Valid.
	testifyassert.NoError(t, validateCreateNodeRequest(&view.CreateNodeRequest{
		FlavorId: "f1", PrivateIP: "1.2.3.4", SSHSecretId: "s1",
	}))
}

func TestGetPrimusTaints(t *testing.T) {
	taints := []corev1.Taint{
		{Key: v1.PrimusSafePrefix + "gpu-fault", Value: "true", Effect: corev1.TaintEffectNoSchedule},
		{Key: "user-taint", Value: "x", Effect: corev1.TaintEffectNoSchedule},
	}
	result := getPrimusTaints(taints)
	testifyassert.Len(t, result, 1)
	assert.Equal(t, "gpu-fault", result[0].Key)
}

func TestGetNodeCustomerLabels(t *testing.T) {
	in := map[string]string{
		v1.PrimusSafePrefix + "internal": "x",
		v1.KubernetesControlPlane:        "",
		"team":                           "infra",
	}
	out := getNodeCustomerLabels(in)
	testifyassert.Equal(t, map[string]string{"team": "infra"}, out)
}

func TestConvertToNodeBriefResponse(t *testing.T) {
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Spec:       v1.NodeSpec{PrivateIP: "10.0.0.1"},
	}
	resp := convertToNodeBriefResponse(node)
	assert.Equal(t, "node-1", resp.NodeId)
	assert.Equal(t, "10.0.0.1", resp.InternalIP)
}

func TestCvtToListNodeRebootSql(t *testing.T) {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	query := &view.ListNodeRebootLogRequest{
		SinceTime: time.Now().Add(-time.Hour),
		UntilTime: time.Now(),
		SortBy:    "creation_time",
		Order:     dbclient.DESC,
	}
	sql, orderBy := cvtToListNodeRebootSql(query, node)
	testifyassert.NotNil(t, sql)
	testifyassert.NotEmpty(t, orderBy)

	// Without time range filters.
	sql2, _ := cvtToListNodeRebootSql(&view.ListNodeRebootLogRequest{SortBy: "creation_time", Order: dbclient.DESC}, node)
	testifyassert.NotNil(t, sql2)
}

func TestGenerateWorkloadInfo(t *testing.T) {
	wl := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl-1"},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: "PyTorchJob"},
			Workspace:        "ws-1",
		},
	}
	info := generateWorkloadInfo(wl)
	assert.Equal(t, "wl-1", info.Id)
	assert.Equal(t, "PyTorchJob", info.Kind)
	assert.Equal(t, "ws-1", info.WorkspaceId)
}

// --- merged from node_more_test.go ---

func TestGetAdminNode(t *testing.T) {
	h, _ := newAdminHandlerWithObjects(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

	_, err := h.getAdminNode(context.Background(), "")
	testifyassert.Error(t, err)

	n, err := h.getAdminNode(context.Background(), "node-1")
	testifyassert.NoError(t, err)
	assert.Equal(t, "node-1", n.Name)

	_, err = h.getAdminNode(context.Background(), "missing")
	testifyassert.Error(t, err)
}

func TestGetUsedResourceNoWorkspace(t *testing.T) {
	h, _ := newAdminHandlerWithObjects()
	// Node without a workspace label -> early return (nil, nil).
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	res, err := h.getUsedResource(context.Background(), node)
	testifyassert.NoError(t, err)
	testifyassert.Nil(t, res)
}

func TestBuildListNodeBriefResponse(t *testing.T) {
	nodes := []*v1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: v1.NodeSpec{PrivateIP: "10.0.0.1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: v1.NodeSpec{PrivateIP: "10.0.0.2"}},
	}
	resp, err := buildListNodeBriefResponse(2, nodes)
	testifyassert.NoError(t, err)
	briefResp, ok := resp.(*view.ListNodeBriefResponse)
	testifyassert.True(t, ok)
	assert.Equal(t, 2, briefResp.TotalCount)
	testifyassert.Len(t, briefResp.Items, 2)
}

func TestGetNodeHandlerNoWorkspace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.GetNode(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetNodeFlavorAvailHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	nf := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: "flavor-1"},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Product: "AMD_EPYC", Quantity: resource.MustParse("128")},
			Memory: resource.MustParse("256Gi"),
			Gpu:    &v1.GpuChip{Product: "MI300X", ResourceName: "amd.com/gpu", Quantity: resource.MustParse("8")},
		},
	}
	h, user := newAdminHandlerWithObjects(nf)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "flavor-1")
	h.GetNodeFlavorAvail(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetWorkspaceDisplayName(t *testing.T) {
	ws := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ws-1",
			Labels: map[string]string{v1.DisplayNameLabel: "My Workspace"},
		},
	}
	h, _ := newAdminHandlerWithObjects(ws)

	name, err := h.getWorkspaceDisplayName(context.Background(), "ws-1")
	testifyassert.NoError(t, err)
	assert.Equal(t, "My Workspace", name)

	_, err = h.getWorkspaceDisplayName(context.Background(), "missing")
	testifyassert.Error(t, err)
}

func TestGetNodePodLog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{v1.ClusterIdLabel: "c1"},
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "node-agent-pod", Namespace: common.PrimusSafeNamespace,
		Labels: map[string]string{
			v1.ClusterManageClusterLabel: "c1",
			v1.ClusterManageNodeLabel:    "node-1",
		},
		CreationTimestamp: metav1.Now(),
	}}
	h, user := newFullHandler([]client.Object{node}, pod)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.GetNodePodLog(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestListNodeRebootLogHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	h, user := newAdminHandlerWithObjects(node)
	mockDB := mock_client.NewMockInterface(ctrl)
	h.dbClient = mockDB
	mockDB.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]*dbclient.OpsJob{{JobId: "job-1"}}, nil)
	mockDB.EXPECT().CountJobs(gomock.Any(), gomock.Any()).Return(1, nil)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "node-1")
	h.ListNodeRebootLog(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

// The reboot logs of a node are the 100 newest unless the query says otherwise.
func TestListNodeRebootLog_Defaults(t *testing.T) {
	for query, want := range map[string]struct {
		limit int
		order string
	}{
		"":                  {view.DefaultQueryLimit, dbclient.DESC},
		"limit=5&order=asc": {5, dbclient.ASC},
	} {
		h, user := newAdminHandlerWithObjects(&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})
		mockDB := mock_client.NewMockInterface(gomock.NewController(t))
		h.dbClient = mockDB
		var orderBy []string
		mockDB.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), want.limit, 0).DoAndReturn(
			func(_ context.Context, _ any, order []string, _, _ int) ([]*dbclient.OpsJob, error) {
				orderBy = order
				return nil, nil
			})
		mockDB.EXPECT().CountJobs(gomock.Any(), gomock.Any()).Return(0, nil)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "node-1")
		_, err := h.listNodeRebootLog(c)
		testifyassert.NoError(t, err)
		testifyassert.Contains(t, orderBy[0], "creation_time "+want.order)
	}
}

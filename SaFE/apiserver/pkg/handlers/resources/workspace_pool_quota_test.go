/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const poolTestNamespace = "crusoe-oai"

// poolTestObject builds a GPUPool of the namespace. A negative held leaves status.actualRunning out.
func poolTestObject(name, namespace, capUnit string, held, limit int64) *unstructured.Unstructured {
	spec := map[string]interface{}{
		"namespace": namespace,
		"qos":       map[string]interface{}{"maxRunning": limit},
	}
	if capUnit != "" {
		spec["capUnit"] = capUnit
	}
	status := map[string]interface{}{"phase": "Ready"}
	if held >= 0 {
		status["actualRunning"] = held
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "autopilot.amd.com/v1alpha1",
		"kind":       "GPUPool",
		"metadata":   map[string]interface{}{"name": name},
		"spec":       spec,
		"status":     status,
	}}
}

// poolTestBudget is the budget of machines of 8 GPUs and 96 CPUs each.
func poolTestBudget(machines int64) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU: *resource.NewQuantity(96*machines, resource.DecimalSI),
		common.AmdGpu:      *resource.NewQuantity(8*machines, resource.DecimalSI),
	}
}

// poolTestQuota builds a resource list of GPUs and CPUs.
func poolTestQuota(gpu, cpu int64) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU: *resource.NewQuantity(cpu, resource.DecimalSI),
		common.AmdGpu:      *resource.NewQuantity(gpu, resource.DecimalSI),
	}
}

// TestReadPoolOccupancy checks which pools of a namespace are summed and when the occupancy is not stated.
func TestReadPoolOccupancy(t *testing.T) {
	tests := []struct {
		name  string
		pools []runtime.Object
		ok    bool
		want  poolOccupancy
	}{
		{name: "a hosts pool", pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "hosts", 2, 3)},
			ok: true, want: poolOccupancy{held: 2, limit: 3}},
		{name: "a resources pool that holds nothing",
			pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "resources", 0, 3)},
			ok:    true, want: poolOccupancy{limit: 3}},
		{name: "the pools of the namespace are summed", pools: []runtime.Object{
			poolTestObject("a", poolTestNamespace, "hosts", 2, 3),
			poolTestObject("b", poolTestNamespace, "resources", 1, 2),
			poolTestObject("c", "another", "hosts", 5, 5),
		}, ok: true, want: poolOccupancy{held: 3, limit: 5}},
		{name: "no pool of the namespace", pools: []runtime.Object{poolTestObject("c", "another", "hosts", 5, 5)}},
		{name: "a pool that counts jobs", pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "jobs", 2, 3)}},
		{name: "a pool of the default unit", pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "", 2, 3)}},
		{name: "a pool that does not report what it holds",
			pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "hosts", -1, 3)}},
		{name: "one of two pools does not report what it holds", pools: []runtime.Object{
			poolTestObject("a", poolTestNamespace, "hosts", 2, 3),
			poolTestObject("b", poolTestNamespace, "hosts", -1, 2),
		}},
		{name: "a pool without a limit", pools: []runtime.Object{poolTestObject("a", poolTestNamespace, "hosts", 0, 0)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{gpuPoolGVR: "GPUPoolList"}, tt.pools...)
			got, ok := readPoolOccupancy(context.Background(), dynamicClient, poolTestNamespace)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.want, got)
			}
		})
	}
	_, ok := readPoolOccupancy(context.Background(), nil, poolTestNamespace)
	assert.False(t, ok)
}

// TestReadPoolOccupancyGivesUpAfterTheTimeout checks that a data plane that does not answer leaves the occupancy
// unstated once poolReadTimeout has passed.
func TestReadPoolOccupancyGivesUpAfterTheTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	dynamicClient, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	assert.NoError(t, err)

	previous := poolReadTimeout
	poolReadTimeout = 50 * time.Millisecond
	defer func() { poolReadTimeout = previous }()

	start := time.Now()
	_, ok := readPoolOccupancy(context.Background(), dynamicClient, poolTestNamespace)
	assert.False(t, ok)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// TestPoolHeldResources checks the share of the budget that the held machines take.
func TestPoolHeldResources(t *testing.T) {
	tests := []struct {
		name      string
		occupancy poolOccupancy
		wantGpu   int64
		wantCpu   int64
	}{
		{name: "nothing held", occupancy: poolOccupancy{limit: 3}},
		{name: "two of three machines", occupancy: poolOccupancy{held: 2, limit: 3}, wantGpu: 16, wantCpu: 192},
		{name: "every machine", occupancy: poolOccupancy{held: 3, limit: 3}, wantGpu: 24, wantCpu: 288},
		{name: "more than the limit is the whole budget", occupancy: poolOccupancy{held: 4, limit: 3}, wantGpu: 24, wantCpu: 288},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			held := poolHeldResources(poolTestBudget(3), tt.occupancy)
			gpu, cpu := held[common.AmdGpu], held[corev1.ResourceCPU]
			assert.Equal(t, tt.wantGpu, gpu.Value())
			assert.Equal(t, tt.wantCpu, cpu.Value())
		})
	}
}

// TestPoolHeldResourcesKeepsFractionalCPU checks that a budget of a fraction of a CPU is shared out in millicores.
func TestPoolHeldResourcesKeepsFractionalCPU(t *testing.T) {
	budget := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("500m"),
		corev1.ResourceMemory: resource.MustParse("3Gi"),
	}
	held := poolHeldResources(budget, poolOccupancy{held: 1, limit: 2})
	cpu, memory := held[corev1.ResourceCPU], held[corev1.ResourceMemory]
	assert.Equal(t, int64(250), cpu.MilliValue())
	assert.Equal(t, int64(3<<29), memory.Value())

	avail := availAfterPoolHeld(budget, held, budget)
	availCpu := avail[corev1.ResourceCPU]
	assert.Equal(t, int64(250), availCpu.MilliValue())

	// Three machines of 191500m each, two of them held.
	budget = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("574500m")}
	held = poolHeldResources(budget, poolOccupancy{held: 2, limit: 3})
	cpu = held[corev1.ResourceCPU]
	assert.Equal(t, int64(383000), cpu.MilliValue())
}

// poolTestObjectHolding builds a resources GPUPool of the namespace that reports the amounts it holds.
func poolTestObjectHolding(name, namespace string, held, limit int64,
	amounts map[string]interface{}) *unstructured.Unstructured {
	pool := poolTestObject(name, namespace, poolCapUnitResources, held, limit)
	pool.Object["status"].(map[string]interface{})["heldResources"] = amounts
	return pool
}

// TestReadPoolOccupancyReadsHeldResources checks that the amounts the pools report are summed, and left out
// unless every pool of the namespace reports them as non-negative quantities.
func TestReadPoolOccupancyReadsHeldResources(t *testing.T) {
	gpu, cpu := string(common.AmdGpu), string(corev1.ResourceCPU)
	tests := []struct {
		name    string
		pools   []runtime.Object
		stated  bool
		wantGpu int64
		wantCpu int64
	}{
		{name: "a pool that reports amounts", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: "57", cpu: "684500m"}),
		}, stated: true, wantGpu: 57, wantCpu: 684500},
		{name: "an amount that is a number", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: int64(57)}),
		}, stated: true, wantGpu: 57},
		{name: "the amounts of the namespace are summed", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: "57", cpu: "684"}),
			poolTestObjectHolding("b", poolTestNamespace, 0, 2, map[string]interface{}{gpu: "3", cpu: "500m"}),
			poolTestObjectHolding("c", "another", 1, 2, map[string]interface{}{gpu: "8"}),
		}, stated: true, wantGpu: 60, wantCpu: 684500},
		{name: "one of two pools does not report amounts", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: "57"}),
			poolTestObject("b", poolTestNamespace, poolCapUnitHosts, 1, 2),
		}},
		{name: "an amount that is not a quantity", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: "many"}),
		}},
		{name: "a negative amount", pools: []runtime.Object{
			poolTestObjectHolding("a", poolTestNamespace, 7, 18, map[string]interface{}{gpu: "-1"}),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{gpuPoolGVR: "GPUPoolList"}, tt.pools...)
			got, ok := readPoolOccupancy(context.Background(), dynamicClient, poolTestNamespace)
			assert.True(t, ok)
			assert.Equal(t, tt.stated, got.resources != nil)
			heldGpu, heldCpu := got.resources[common.AmdGpu], got.resources[corev1.ResourceCPU]
			assert.Equal(t, tt.wantGpu, heldGpu.Value())
			assert.Equal(t, tt.wantCpu, heldCpu.MilliValue())
		})
	}
}

// TestPoolHeldResourcesUsesReportedAmounts checks that a resource the pools report takes that amount, at most
// the budget, and that any other resource of the budget takes the share of the held machines.
func TestPoolHeldResourcesUsesReportedAmounts(t *testing.T) {
	budget := poolTestBudget(18)
	budget[corev1.ResourceEphemeralStorage] = resource.MustParse("18Gi")
	occupancy := poolOccupancy{held: 7, limit: 18, resources: corev1.ResourceList{
		common.AmdGpu:         resource.MustParse("57"),
		corev1.ResourceCPU:    resource.MustParse("2000"),
		corev1.ResourceMemory: resource.MustParse("64Gi"),
	}}
	held := poolHeldResources(budget, occupancy)
	gpu, cpu, storage := held[common.AmdGpu], held[corev1.ResourceCPU], held[corev1.ResourceEphemeralStorage]
	assert.Equal(t, int64(57), gpu.Value())
	assert.Equal(t, int64(96*18), cpu.Value())
	assert.Equal(t, int64(7<<30), storage.Value())
	assert.NotContains(t, held, corev1.ResourceMemory)

	avail := availAfterPoolHeld(budget, held, poolTestQuota(95, 96*18))
	availGpu, availCpu := avail[common.AmdGpu], avail[corev1.ResourceCPU]
	assert.Equal(t, int64(87), availGpu.Value())
	assert.Equal(t, int64(0), availCpu.Value())
}

// TestAvailAfterPoolHeld checks that the available quota is the budget less the larger of the two counts.
func TestAvailAfterPoolHeld(t *testing.T) {
	budget := poolTestBudget(3)
	tests := []struct {
		name         string
		heldMachines int64
		avail        corev1.ResourceList
		wantAvailGpu int64
		wantAvailCpu int64
	}{
		{name: "the pool holds more than the workloads use", heldMachines: 3, avail: poolTestQuota(24, 288)},
		{name: "the pool holds whole machines of a small workload", heldMachines: 1, avail: poolTestQuota(23, 284),
			wantAvailGpu: 16, wantAvailCpu: 192},
		{name: "the workloads use more than the pool reports", heldMachines: 0, avail: poolTestQuota(17, 248),
			wantAvailGpu: 17, wantAvailCpu: 248},
		{name: "each resource takes its own larger count", heldMachines: 1, avail: poolTestQuota(20, 168),
			wantAvailGpu: 16, wantAvailCpu: 168},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			held := poolHeldResources(budget, poolOccupancy{held: tt.heldMachines, limit: 3})
			avail := availAfterPoolHeld(budget, held, tt.avail)
			availGpu, availCpu := avail[common.AmdGpu], avail[corev1.ResourceCPU]
			assert.Equal(t, tt.wantAvailGpu, availGpu.Value())
			assert.Equal(t, tt.wantAvailCpu, availCpu.Value())
		})
	}
}

// TestExternalPoolHeldOnlyForExternalWorkspaces checks that a workspace without a readable pool keeps its quota.
func TestExternalPoolHeldOnlyForExternalWorkspaces(t *testing.T) {
	h := Handler{}
	ws := genMockWorkspace("test-cluster", "vk-mi355x")
	_, ok := h.externalPoolHeld(context.Background(), ws)
	assert.False(t, ok)
	ws.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
	_, ok = h.externalPoolHeld(context.Background(), ws)
	assert.False(t, ok)
}

// TestWorkspaceUsedQuotaOnUnavailableNodes checks that a running Pod on a node that is not available counts in
// the used quota of an external workspace, and not in that of any other workspace.
func TestWorkspaceUsedQuotaOnUnavailableNodes(t *testing.T) {
	const clusterId, flavor = "test-cluster", "vk-mi355x"
	tests := []struct {
		name        string
		external    bool
		wantUsedGpu int64
	}{
		{name: "external", external: true, wantUsedGpu: 8},
		{name: "not external", wantUsedGpu: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := genMockWorkspace(clusterId, flavor)
			if tt.external {
				ws.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
			}
			ws.Status.TotalResources = poolTestBudget(3)
			ready := genAvailableNode("node-ready", clusterId, ws.Name, flavor, genMockNodeResource(96, 1<<30, 8))
			unavailable := genAvailableNode("node-unavailable", clusterId, ws.Name, flavor, genMockNodeResource(96, 1<<30, 8))
			unavailable.Status.MachineStatus.Phase = ""
			// Two running replicas of 4 GPUs each, one on each node.
			wl := genMockWorkload(clusterId, ws.Name)
			wl.Status.Pods = []v1.WorkloadPod{{AdminNodeName: ready.Name}, {AdminNodeName: unavailable.Name}}
			fakeClient := fake.NewClientBuilder().WithObjects(ws, ready, unavailable, wl).WithStatusSubresource(wl).
				WithScheme(scheme.Scheme).Build()
			h := Handler{Client: fakeClient}

			used, nodeCount, err := h.getWorkspaceUsedQuota(context.Background(), ws)
			assert.NoError(t, err)
			usedGpu := used[common.AmdGpu]
			assert.Equal(t, tt.wantUsedGpu, usedGpu.Value())
			assert.Equal(t, 1, nodeCount)
		})
	}
}

// TestExternalWorkspaceQuotaAddsUpToTheBudget checks that the used and the available quota of an external
// workspace count the same Pods of a running workload, whether a Pod is on an available node, on a node that is
// not available, or on no node yet.
func TestExternalWorkspaceQuotaAddsUpToTheBudget(t *testing.T) {
	const clusterId, flavor = "test-cluster", "vk-mi355x"
	const readyNode, unavailableNode = "node-ready", "node-unavailable"
	tests := []struct {
		name      string
		pods      []v1.WorkloadPod
		nodeUsage []v1.NodePodUsage
		wantUsed  int64
	}{
		{name: "a Pod on no node yet", wantUsed: 8,
			pods: []v1.WorkloadPod{{AdminNodeName: readyNode}, {Phase: corev1.PodPending}}},
		{name: "a Pod on no node yet, from the node usage", wantUsed: 8, nodeUsage: []v1.NodePodUsage{
			{Node: readyNode, Running: map[string]int{"0": 1}, Active: map[string]int{"0": 1}},
			{Active: map[string]int{"0": 1}},
		}},
		{name: "a Pod on a node that is not available", wantUsed: 8,
			pods: []v1.WorkloadPod{{AdminNodeName: readyNode}, {AdminNodeName: unavailableNode}}},
		{name: "a Pod on a node that is not available, from the node usage", wantUsed: 8, nodeUsage: []v1.NodePodUsage{
			{Node: readyNode, Running: map[string]int{"0": 1}, Active: map[string]int{"0": 1}},
			{Node: unavailableNode, Running: map[string]int{"0": 1}, Active: map[string]int{"0": 1}},
		}},
		{name: "a Pod that has terminated", wantUsed: 4,
			pods: []v1.WorkloadPod{{AdminNodeName: readyNode}, {AdminNodeName: readyNode, Phase: corev1.PodSucceeded}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := genMockWorkspace(clusterId, flavor)
			ws.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
			ws.Status.TotalResources = poolTestBudget(3)
			ready := genAvailableNode(readyNode, clusterId, ws.Name, flavor, genMockNodeResource(96, 1<<30, 8))
			unavailable := genAvailableNode(unavailableNode, clusterId, ws.Name, flavor, genMockNodeResource(96, 1<<30, 8))
			unavailable.Status.MachineStatus.Phase = ""
			// A running workload of two replicas of 4 GPUs each.
			wl := genMockWorkload(clusterId, ws.Name)
			wl.Status.Pods, wl.Status.NodeUsage = tt.pods, tt.nodeUsage
			fakeClient := fake.NewClientBuilder().WithObjects(ws, ready, unavailable, wl).WithStatusSubresource(wl).
				WithScheme(scheme.Scheme).Build()
			h := Handler{Client: fakeClient}

			used, _, err := h.getWorkspaceUsedQuota(context.Background(), ws)
			assert.NoError(t, err)
			avail, err := h.getWorkspaceAvailQuota(context.Background(), ws)
			assert.NoError(t, err)
			usedGpu, availGpu := used[common.AmdGpu], avail[common.AmdGpu]
			assert.Equal(t, tt.wantUsed, usedGpu.Value())
			assert.Equal(t, 24-tt.wantUsed, availGpu.Value())
		})
	}
}

// TestWorkspaceQuotaCountsDispatchedWorkloads checks that a dispatched workload that is not running yet counts
// its whole request in an external workspace, and nothing in any other workspace.
func TestWorkspaceQuotaCountsDispatchedWorkloads(t *testing.T) {
	const clusterId, flavor = "test-cluster", "vk-mi355x"
	tests := []struct {
		name         string
		external     bool
		dispatched   bool
		wantUsedGpu  int64
		wantAvailGpu int64
	}{
		{name: "external and dispatched", external: true, dispatched: true, wantUsedGpu: 8, wantAvailGpu: 16},
		{name: "external and not dispatched", external: true, wantUsedGpu: 0, wantAvailGpu: 24},
		{name: "not external", dispatched: true, wantUsedGpu: 0, wantAvailGpu: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := genMockWorkspace(clusterId, flavor)
			if tt.external {
				ws.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
			}
			ws.Status.TotalResources = poolTestBudget(3)
			// Two replicas of 4 GPUs each, with no Pod yet.
			wl := genMockWorkload(clusterId, ws.Name)
			wl.Status.Phase = v1.WorkloadPending
			if !tt.dispatched {
				delete(wl.Annotations, v1.WorkloadDispatchedAnnotation)
			}
			fakeClient := fake.NewClientBuilder().WithObjects(ws, wl).WithStatusSubresource(wl).
				WithScheme(scheme.Scheme).Build()
			h := Handler{Client: fakeClient}

			used, _, err := h.getWorkspaceUsedQuota(context.Background(), ws)
			assert.NoError(t, err)
			avail, err := h.getWorkspaceAvailQuota(context.Background(), ws)
			assert.NoError(t, err)
			usedGpu, availGpu := used[common.AmdGpu], avail[common.AmdGpu]
			assert.Equal(t, tt.wantUsedGpu, usedGpu.Value())
			assert.Equal(t, tt.wantAvailGpu, availGpu.Value())
		})
	}
}

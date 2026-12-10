/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func mi355Node() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("236"),
		corev1.ResourceMemory: resource.MustParse("2048Gi"),
		common.AmdGpu:         resource.MustParse("8"),
	}
}

func podGroup(replica int, cpu, gpu string) v1.WorkloadResource {
	return v1.WorkloadResource{Replica: replica, CPU: cpu, Memory: "64Gi", GPU: gpu, GPUName: common.AmdGpu}
}

func groupWorkload(groups ...v1.WorkloadResource) *v1.Workload {
	return &v1.Workload{Spec: v1.WorkloadSpec{Resources: groups}}
}

func TestNodeCountPacksPods(t *testing.T) {
	cases := []struct {
		name   string
		groups []v1.WorkloadResource
		want   int
	}{
		{"whole nodes", []v1.WorkloadResource{podGroup(1, "100", "8"), podGroup(3, "100", "8")}, 4},
		{"halves pair up", []v1.WorkloadResource{podGroup(8, "50", "4")}, 4},
		{"30 cards of 5 do not pair", []v1.WorkloadResource{podGroup(6, "50", "5")}, 6},
		{"small pods fill the gaps", []v1.WorkloadResource{podGroup(2, "50", "6"), podGroup(2, "20", "2")}, 2},
		{"cpu head shares a gpu node", []v1.WorkloadResource{podGroup(1, "16", ""), podGroup(4, "200", "8")}, 4},
		{"cpu fills a node first", []v1.WorkloadResource{podGroup(4, "200", "2")}, 4},
		{"no replica", []v1.WorkloadResource{podGroup(0, "200", "8")}, 0},
	}
	for _, c := range cases {
		got, err := NodeCount(groupWorkload(c.groups...), mi355Node(), 1000)
		assert.NilError(t, err, c.name)
		assert.Equal(t, got, c.want, c.name)
	}
}

func TestNodeCountStopsAboveTheLimit(t *testing.T) {
	got, err := NodeCount(groupWorkload(podGroup(100000, "100", "8")), mi355Node(), 4)
	assert.NilError(t, err)
	assert.Equal(t, got, 5)
}

func TestNodeCountDoesNotWalkEveryReplica(t *testing.T) {
	got, err := NodeCount(groupWorkload(podGroup(1<<40, "1", "")), mi355Node(), 4)
	assert.NilError(t, err)
	assert.Equal(t, got, 5)
	// 31 small pods fill the memory left beside the large one, then 32 fit on each node.
	got, err = NodeCount(groupWorkload(podGroup(1000, "1", ""), podGroup(1, "100", "8")), mi355Node(), 1000)
	assert.NilError(t, err)
	assert.Equal(t, got, 32)
}

func TestNodeCountGivesEachPodItsOwnNodeUnderNodeSpread(t *testing.T) {
	w := groupWorkload(podGroup(8, "50", "4"))
	w.Annotations = map[string]string{v1.RequireNodeSpreadAnnotation: v1.TrueStr}
	got, err := NodeCount(w, mi355Node(), 1000)
	assert.NilError(t, err)
	assert.Equal(t, got, 8)
	got, err = NodeCount(w, mi355Node(), 4)
	assert.NilError(t, err)
	assert.Equal(t, got, 5)
}

func TestNodeCountIgnoresResourcesTheNodeDoesNotList(t *testing.T) {
	group := podGroup(2, "100", "4")
	group.EphemeralStorage = "50Gi"
	group.RdmaResource = "1"
	got, err := NodeCount(groupWorkload(group), mi355Node(), 1000)
	assert.NilError(t, err)
	assert.Equal(t, got, 1)
}

func TestNodeCountRequiresAPositiveLimit(t *testing.T) {
	_, err := NodeCount(groupWorkload(podGroup(1, "100", "8")), mi355Node(), 0)
	assert.Assert(t, err != nil)
}

func TestNodeCountRejectsABadQuantity(t *testing.T) {
	_, err := NodeCount(groupWorkload(podGroup(1, "lots", "8")), mi355Node(), 1000)
	assert.Assert(t, err != nil)
}

func TestHoldsExternalBooking(t *testing.T) {
	w := &v1.Workload{}
	assert.Assert(t, !HoldsExternalBooking(w))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	assert.Assert(t, !HoldsExternalBooking(w))
	w.Status.ExternalExecution.ProvisioningRequest = "pr-1"
	assert.Assert(t, HoldsExternalBooking(w))
	assert.Assert(t, !HoldsExternalBooking(nil))

	w.Status.ExternalExecution.ProvisioningRequest = ""
	w.Status.ExternalExecution.ProvisioningAttempt = 2
	assert.Assert(t, HoldsExternalBooking(w), "a rebuild holds the booking before the next request is named")
	w.Status.Phase = v1.WorkloadFailed
	assert.Assert(t, !HoldsExternalBooking(w), "an ended workload has nothing left to rebuild")
}

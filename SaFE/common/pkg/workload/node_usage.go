/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"strconv"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
)

// ridKey encodes a resourceId as the decimal-string map key used by
// NodePodUsage (CRD/OpenAPI map keys must be strings).
func ridKey(rid int8) string {
	return strconv.Itoa(int(rid))
}

// parseRid decodes a NodePodUsage map key back into a resourceId index.
func parseRid(key string) (int, bool) {
	v, err := strconv.Atoi(key)
	if err != nil {
		return 0, false
	}
	return v, true
}

// BuildNodeUsage aggregates a workload's per-pod status (Status.Pods) into the
// O(node) NodePodUsage form stored in etcd. Terminated pods (Succeeded/Failed)
// are excluded. Active counts non-terminated pods per resourceId; Running counts
// pods in the actual Running phase. Unscheduled non-terminated pods (no admin
// node yet) are bucketed under the empty node key so resource totals stay exact.
// It is the canonical producer of NodeUsage so the NodeUsage-derived results
// match the Status.Pods-derived ones.
//
// A nil return means there is no pod detail to aggregate; an empty one means
// every pod has terminated, which at the end of a run is the correct aggregate
// rather than an indication the workload was never offloaded. Whether per-pod
// detail lives in the DB is decided by the offload annotation together with the
// db config, not by the length of this aggregate.
func BuildNodeUsage(w *v1.Workload) []v1.NodePodUsage {
	if w == nil || len(w.Status.Pods) == 0 {
		return nil
	}
	idx := make(map[string]*v1.NodePodUsage)
	order := make([]string, 0)
	for i := range w.Status.Pods {
		p := &w.Status.Pods[i]
		if v1.IsPodTerminated(p) {
			continue
		}
		u, ok := idx[p.AdminNodeName]
		if !ok {
			u = &v1.NodePodUsage{
				Node:    p.AdminNodeName,
				Active:  make(map[string]int),
				Running: make(map[string]int),
			}
			idx[p.AdminNodeName] = u
			order = append(order, p.AdminNodeName)
		}
		key := ridKey(p.ResourceId)
		u.Active[key]++
		if p.Phase == corev1.PodRunning {
			u.Running[key]++
		}
	}
	result := make([]v1.NodePodUsage, 0, len(order))
	for _, n := range order {
		result = append(result, *idx[n])
	}
	return result
}

// totalNodeCountFromUsage counts distinct nodes holding active pods.
func totalNodeCountFromUsage(usage []v1.NodePodUsage) int {
	return len(usage)
}

// resourcesPerNodeFromUsage reproduces GetResourcesPerNode from the aggregate:
// sum(active[rid] * perPodResource[rid]) per real node, with an optional node
// filter. Unscheduled pods (empty node) are skipped, matching IsPodRunning.
func resourcesPerNodeFromUsage(usage []v1.NodePodUsage, allPodResources []corev1.ResourceList,
	adminNodeName string) map[string]corev1.ResourceList {
	result := map[string]corev1.ResourceList{}
	for i := range usage {
		node := usage[i].Node
		if node == "" {
			continue
		}
		if adminNodeName != "" && adminNodeName != node {
			continue
		}
		for ridStr, count := range usage[i].Active {
			rid, ok := parseRid(ridStr)
			if !ok || rid >= len(allPodResources) || count <= 0 {
				continue
			}
			result[node] = addResourceNTimes(result[node], allPodResources[rid], count)
		}
	}
	return result
}

// addResourceNTimes adds podResource to acc n times. This mirrors the legacy
// per-pod accumulation (one AddResource call per pod) so the aggregate result
// is identical to iterating Status.Pods.
func addResourceNTimes(acc, podResource corev1.ResourceList, n int) corev1.ResourceList {
	for i := 0; i < n; i++ {
		acc = quantity.AddResource(acc, podResource)
	}
	return acc
}

// workloadResourceUsageFromUsage reproduces GetWorkloadResourceUsage from the
// aggregate: total over all active pods, available over the non-filtered nodes,
// and the distinct non-filtered node names.
func workloadResourceUsageFromUsage(usage []v1.NodePodUsage, allPodResources []corev1.ResourceList,
	filterNode func(nodeName string) bool) (corev1.ResourceList, corev1.ResourceList, []string) {
	totalResource := make(corev1.ResourceList)
	availableResource := make(corev1.ResourceList)
	availableNodes := make([]string, 0, len(usage))
	for i := range usage {
		node := usage[i].Node
		filtered := filterNode != nil && filterNode(node)
		for ridStr, count := range usage[i].Active {
			rid, ok := parseRid(ridStr)
			if !ok || rid >= len(allPodResources) || count <= 0 {
				continue
			}
			totalResource = addResourceNTimes(totalResource, allPodResources[rid], count)
			if !filtered {
				availableResource = addResourceNTimes(availableResource, allPodResources[rid], count)
			}
		}
		if !filtered {
			availableNodes = append(availableNodes, node)
		}
	}
	return totalResource, availableResource, availableNodes
}

// NodeUsageEquivalent reports whether two aggregates describe the same placement.
// Entries are matched by node instead of by position, and an absent count map
// compares equal to an empty one because the CRD omits empty maps when it
// serialises, so a round trip through etcd cannot by itself signal a difference.
func NodeUsageEquivalent(a, b []v1.NodePodUsage) bool {
	if len(a) != len(b) {
		return false
	}
	index := make(map[string]*v1.NodePodUsage, len(b))
	for i := range b {
		index[b[i].Node] = &b[i]
	}
	for i := range a {
		other, ok := index[a[i].Node]
		if !ok {
			return false
		}
		if !podCountsEqual(a[i].Active, other.Active) || !podCountsEqual(a[i].Running, other.Running) {
			return false
		}
	}
	return true
}

// podCountsEqual compares two resourceId->count maps, treating nil and empty as
// the same value.
func podCountsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for key, count := range a {
		if other, ok := b[key]; !ok || other != count {
			return false
		}
	}
	return true
}

// RunsOnNode reports whether a workload has a running pod on an admin node.
func RunsOnNode(w *v1.Workload, adminNode string) bool {
	if len(w.Status.NodeUsage) > 0 {
		for i := range w.Status.NodeUsage {
			if u := &w.Status.NodeUsage[i]; u.Node == adminNode {
				for _, n := range u.Running {
					if n > 0 {
						return true
					}
				}
			}
		}
		return false
	}
	for i := range w.Status.Pods {
		if p := &w.Status.Pods[i]; p.AdminNodeName == adminNode && v1.IsPodRunning(p) {
			return true
		}
	}
	return false
}

// agentSandboxLabel is on the RayJobs that are a sandbox of the Agent Sandbox service.
const agentSandboxLabel = "agent-sandbox.io/sandbox-id"

// IsUnattended reports whether whoever made a workload looks after it, rather than its owner: a sandbox, a runner of a
// scale set, or a workload of an OpsJob.
func IsUnattended(w *v1.Workload) bool {
	return w.SpecKind() == common.SandboxKind || IsCICDEphemeralRunner(w) || IsOpsJob(w) || v1.GetLabel(w, agentSandboxLabel) != ""
}

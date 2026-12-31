/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

import (
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// IsolationLimit is how many of n nodes may be isolated for the rules to isolate another, with that one: a fifth, and
// one at least.
func IsolationLimit(n int) int { return max(n/5, 1) }

// notIsolation are the prefixes of the taints Kubernetes and its add-ons set, which say what a node is or how it is, not
// that somebody took it out of service.
var notIsolation = []string{"node.kubernetes.io/", "node-role.kubernetes.io/", "node.cloudprovider.kubernetes.io/", "node.cilium.io/",
	"virtual-kubelet.io/"}

// IsVirtual reports whether a node is a virtual-kubelet node, whose taints in SaFE do not reach the cluster.
func IsVirtual(node *v1.Node) bool {
	return node.IsExternal() || node.Labels[v1.VirtualKubeletTypeLabelKey] == v1.VirtualKubeletTypeLabelValue
}

// HasTaintAction reports whether an action of a Fault taints its node.
func HasTaintAction(action string) bool {
	return slices.Contains(strings.Split(action, ","), common.TaintAction)
}

// IsIsolated reports whether something other than the taints in own keeps new workloads off a node: a cordon, a
// taint a person set, or the fault of another kind. The taints of an addon upgrade and of a workload's sticky
// nodes are planned and do not count.
func IsIsolated(node *v1.Node, own map[string]bool) bool {
	if node.Status.Unschedulable {
		return true
	}
	counts := func(t corev1.Taint) bool {
		return t.Effect != corev1.TaintEffectPreferNoSchedule && !own[t.Key] && !IsSystemReservedTaint(t.Key) &&
			!slices.ContainsFunc(notIsolation, func(p string) bool { return strings.HasPrefix(t.Key, p) })
	}
	return slices.ContainsFunc(node.Spec.Taints, counts) || slices.ContainsFunc(node.Status.Taints, counts)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
)

// isolationLimit is how many of n nodes may be isolated for the rules to isolate another, with that one: a fifth, and
// one at least.
func isolationLimit(n int) int { return max(n/5, 1) }

// notIsolation are the prefixes of the taints Kubernetes and its add-ons set, which say what a node is or how it is, not
// that somebody took it out of service.
var notIsolation = []string{"node.kubernetes.io/", "node-role.kubernetes.io/", "node.cloudprovider.kubernetes.io/", "node.cilium.io/",
	"virtual-kubelet.io/"}

// isVirtual reports whether a node is a virtual-kubelet node, whose taints in SaFE do not reach the cluster.
func isVirtual(node *v1.Node) bool {
	return node.IsExternal() || node.Labels[v1.VirtualKubeletTypeLabelKey] == v1.VirtualKubeletTypeLabelValue
}

func hasTaint(action string) bool {
	return slices.Contains(strings.Split(action, ","), common.TaintAction)
}

// isolatedByOthers reports whether something other than the taints in own keeps new workloads off a node: a cordon, a
// taint a person set, or a fault that is not in this round. The taints of an addon upgrade and of a workload's sticky
// nodes are planned and do not count.
func isolatedByOthers(node *v1.Node, own map[string]bool) bool {
	if node.Status.Unschedulable {
		return true
	}
	counts := func(t corev1.Taint) bool {
		return t.Effect != corev1.TaintEffectPreferNoSchedule && !own[t.Key] && !commonfaults.IsSystemReservedTaint(t.Key) &&
			!slices.ContainsFunc(notIsolation, func(p string) bool { return strings.HasPrefix(t.Key, p) })
	}
	return slices.ContainsFunc(node.Spec.Taints, counts) || slices.ContainsFunc(node.Status.Taints, counts)
}

// isolationWish is what the rule, as it is now, asks for a Fault: the signal that asks to isolate the node, of those that
// have held during the Fault, and why it is not isolated for it when that does not depend on other nodes.
func isolationWish(f *openFault) (source *v1.FaultSource, reason string) {
	asks := slices.ContainsFunc(f.spec.Sources, func(s v1.FaultSource) bool { return s.Action == v1.FaultActionIsolate })
	for i := range f.status.Signals {
		s := f.spec.Source(f.status.Signals[i].Source)
		if s == nil || s.Action != v1.FaultActionIsolate {
			continue
		}
		if source == nil || source.Observe && !s.Observe || !unlimited(source) && unlimited(s) && s.Observe == source.Observe {
			source = s
		}
	}
	switch {
	case !asks:
		return nil, v1.FaultNotRequested
	case isVirtual(f.node):
		return nil, v1.FaultVirtualNode
	case source == nil:
		return nil, v1.FaultLightSignal
	case f.fault.Spec.StoppedBy != "":
		return source, v1.FaultStopped
	case source.Observe:
		return source, v1.FaultObserved
	}
	return source, ""
}

// unlimited reports whether a signal isolates its node over the limit too: a node with one of Kubernetes' conditions
// takes no work as it should anyway. GPUs that are missing are not such a condition, since a broken device plugin makes
// them missing on every node at once.
func unlimited(s *v1.FaultSource) bool { return s.NodeCondition.IsKubernetes() }

// decideIsolation sets the action of every open Fault of a cluster, or why it has none. A node isolated already stays so
// while its rule asks for it. The others are isolated up to the limit, the critical ones first; those over it wait and
// are looked at again every round.
func decideIsolation(cluster string, nodes []v1.Node, open []*openFault, silences []v1.AlertSilence) {
	own := map[string]map[string]bool{}
	for _, f := range open {
		if own[f.node.Name] == nil {
			own[f.node.Name] = map[string]bool{}
		}
		own[f.node.Name][commonfaults.GenerateTaintKey(f.rule.RuleID())] = true
	}
	total, isolated := 0, map[string]bool{}
	for i := range nodes {
		if isVirtual(&nodes[i]) {
			continue
		}
		total++
		if isolatedByOthers(&nodes[i], own[nodes[i].Name]) {
			isolated[nodes[i].Name] = true
		}
	}
	var waiting []*openFault
	for _, f := range open {
		if f.end != "" {
			continue
		}
		source, reason := isolationWish(f)
		f.status.IsolationSource, f.reason, f.isolate = "", reason, false
		if source != nil {
			f.status.IsolationSource = source.Name
		}
		switch {
		case reason != "":
		case hasTaint(f.fault.Spec.Action):
			f.isolate, isolated[f.node.Name] = true, true
		case silencedBy(silences, faultLabels(cluster, f)):
			f.reason = v1.FaultSilenced
		case unlimited(source):
			f.isolate, isolated[f.node.Name] = true, true
		default:
			waiting = append(waiting, f)
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool {
		a, b := waiting[i], waiting[j]
		if x, y := severityRank(a.spec.Severity), severityRank(b.spec.Severity); x != y {
			return x < y
		}
		if x, y := a.began(), b.began(); !x.Equal(y) {
			return x.Before(y)
		}
		return a.fault.Name < b.fault.Name
	})
	limit := isolationLimit(total)
	for _, f := range waiting {
		if !isolated[f.node.Name] && len(isolated) >= limit {
			f.reason = v1.FaultClusterLimit
			continue
		}
		f.isolate, isolated[f.node.Name] = true, true
	}
}

func severityRank(s v1.AlertSeverity) int {
	switch s {
	case v1.AlertSeverityCritical:
		return 0
	case v1.AlertSeverityWarning:
		return 1
	}
	return 2
}

// faultLabels are what silences match of a Fault of a node.
func faultLabels(cluster string, f *openFault) map[string]string {
	return alerting.SilenceLabels(cluster, f.rule.Name, string(f.spec.Severity),
		map[string]string{"rule": f.rule.Name, "node": f.node.GetK8sNodeName()})
}

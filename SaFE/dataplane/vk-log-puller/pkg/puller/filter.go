/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package puller watches workload Pods on virtual-kubelet nodes and follows
// their container logs through the apiserver.
package puller

import (
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
)

// Wanted reports whether the puller follows the logs of pod: it carries the
// workload id label, is scheduled, and runs on a virtual-kubelet node (the
// node the Pod is bound to, which may be nil when it is not known).
func Wanted(pod *corev1.Pod, node *corev1.Node, nodeLabel string) bool {
	if pod == nil || pod.Labels[doc.WorkloadIDLabel] == "" || pod.Spec.NodeName == "" {
		return false
	}
	return isVKNode(node, nodeLabel)
}

// isVKNode reports whether node carries nodeLabel, given as "key=value"; a
// value-less "key" matches the label's presence with any value.
func isVKNode(node *corev1.Node, nodeLabel string) bool {
	if node == nil || nodeLabel == "" {
		return false
	}
	key, want, hasValue := strings.Cut(nodeLabel, "=")
	got, ok := node.Labels[key]
	return ok && (!hasValue || got == want)
}

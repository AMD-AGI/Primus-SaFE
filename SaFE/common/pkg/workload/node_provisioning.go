/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// NodeProvisioningConditionType is the Pod condition Autopilot writes on a pending Pod to say why it has no node.
const NodeProvisioningConditionType corev1.PodConditionType = "autopilot.amd.com/NodeProvisioning"

// NodeProvisioningReason is a scheduler-neutral reason of the NodeProvisioning condition.
type NodeProvisioningReason string

const (
	NodeRequested     NodeProvisioningReason = "NodeRequested"
	NodeRequestHeld   NodeProvisioningReason = "NodeRequestHeld"
	QueuedAtSite      NodeProvisioningReason = "QueuedAtSite"
	QoSLimit          NodeProvisioningReason = "QoSLimit"
	AccountLimit      NodeProvisioningReason = "AccountLimit"
	SubmissionLimit   NodeProvisioningReason = "SubmissionLimit"
	HeldAtSite        NodeProvisioningReason = "HeldAtSite"
	CannotStart       NodeProvisioningReason = "CannotStart"
	NodeBootstrapping NodeProvisioningReason = "NodeBootstrapping"
)

// nodeProvisioningSentences maps each waiting reason to a one-sentence explanation.
var nodeProvisioningSentences = map[NodeProvisioningReason]string{
	NodeRequested:     "A node is being requested from the site for this pod.",
	NodeRequestHeld:   "No node is requested for this pod now: its pool refuses the purchase.",
	QueuedAtSite:      "The node's job is waiting in the site's queue for nodes.",
	QoSLimit:          "The node's job is held back because the QoS group has used its shared allowance.",
	AccountLimit:      "The node's job is held back because the submit account already runs as many jobs as it may.",
	SubmissionLimit:   "The node's job is held back by another limit of its own submission.",
	HeldAtSite:        "The site holds the node's job out of scheduling until someone releases it.",
	CannotStart:       "The site will never start the node's job as it was submitted.",
	NodeBootstrapping: "The node's job started at the site and its node is coming up.",
}

// NodeProvisioningWait is a waiting reason read from a pod, with the free-form message written beside it.
type NodeProvisioningWait struct {
	Reason  NodeProvisioningReason
	Message string
}

// Sentence returns the fixed explanation of the reason.
func (w NodeProvisioningWait) Sentence() string {
	return nodeProvisioningSentences[w.Reason]
}

// NodeProvisioningWaitOf reads the waiting reason of a pod from its NodeProvisioning condition.
// It reports false when the pod is not an unbound pending pod, or the condition is absent, not False,
// or carries a reason outside the known set. An absent condition means the pod was not told.
func NodeProvisioningWaitOf(pod *corev1.Pod) (NodeProvisioningWait, bool) {
	if pod == nil || pod.DeletionTimestamp != nil || pod.Spec.NodeName != "" || pod.Status.Phase != corev1.PodPending {
		return NodeProvisioningWait{}, false
	}
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type != NodeProvisioningConditionType {
			continue
		}
		reason := NodeProvisioningReason(strings.TrimSpace(c.Reason))
		if c.Status != corev1.ConditionFalse {
			return NodeProvisioningWait{}, false
		}
		if _, known := nodeProvisioningSentences[reason]; !known {
			return NodeProvisioningWait{}, false
		}
		return NodeProvisioningWait{Reason: reason, Message: strings.TrimSpace(c.Message)}, true
	}
	return NodeProvisioningWait{}, false
}

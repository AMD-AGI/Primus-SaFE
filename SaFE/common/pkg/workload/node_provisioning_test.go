/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func nodeProvisioningPod(status corev1.ConditionStatus, reason, message string) *corev1.Pod {
	return &corev1.Pod{
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{{
				Type: NodeProvisioningConditionType, Status: status, Reason: reason, Message: message,
			}},
		},
	}
}

// TestNodeProvisioningWaitOf checks that only a False condition with a known reason on an unbound pending pod is read.
func TestNodeProvisioningWaitOf(t *testing.T) {
	for reason := range nodeProvisioningSentences {
		wait, ok := NodeProvisioningWaitOf(nodeProvisioningPod(corev1.ConditionFalse, string(reason), " site words "))
		assert.True(t, ok, reason)
		assert.Equal(t, reason, wait.Reason)
		assert.Equal(t, "site words", wait.Message)
		assert.NotEmpty(t, wait.Sentence())
	}

	bound := nodeProvisioningPod(corev1.ConditionFalse, string(QoSLimit), "")
	bound.Spec.NodeName = "n1"
	deleting := nodeProvisioningPod(corev1.ConditionFalse, string(QoSLimit), "")
	deleting.DeletionTimestamp = &metav1.Time{}
	running := nodeProvisioningPod(corev1.ConditionFalse, string(QoSLimit), "")
	running.Status.Phase = corev1.PodRunning
	for name, pod := range map[string]*corev1.Pod{
		"nil":            nil,
		"no condition":   {Status: corev1.PodStatus{Phase: corev1.PodPending}},
		"true condition": nodeProvisioningPod(corev1.ConditionTrue, "NodeBound", ""),
		"unknown reason": nodeProvisioningPod(corev1.ConditionFalse, "Whatever", ""),
		"bound":          bound,
		"deleting":       deleting,
		"running":        running,
	} {
		_, ok := NodeProvisioningWaitOf(pod)
		assert.False(t, ok, name)
	}
}

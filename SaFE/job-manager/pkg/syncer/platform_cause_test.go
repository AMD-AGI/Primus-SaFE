/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"testing"
	"time"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// The cause is read from the record as the syncer writes it: the pod's reason and message, then its condition.
func TestPlatformEnd(t *testing.T) {
	at := time.Date(2027, 1, 8, 8, 0, 0, 0, time.Local)
	for name, tc := range map[string]struct {
		reason, message, disruption, disruptionMessage string
		want                                           v1.FailureCause
	}{
		"the scheduler's preemption":    {"", "", "PreemptionByScheduler", "preempted to accommodate a higher priority pod", v1.FailurePreempted},
		"an external preemption":        {"Preempted", "the node was taken back", "", "", v1.FailurePreempted},
		"pods removed for a taint":      {"", "", "DeletionByTaintManager", "Taint manager: deleting due to NoExecute taint", v1.FailureNodeLost},
		"pods of a node that is gone":   {"", "", "DeletionByPodGC", "PodGC: node no longer exists", v1.FailureNodeLost},
		"the reason NodeLost":           {"NodeLost", "", "", "", v1.FailureNodeLost},
		"a drain":                       {"", "", "EvictionByEvictionAPI", "Eviction API: evicting", v1.FailureEvicted},
		"pressure on the node":          {"Evicted", "The node was low on resource: memory. Threshold quantity: 100Mi", "TerminationByKubelet", "The node was low on resource: memory.", v1.FailureEvicted},
		"pressure without a condition":  {"Evicted", "The node had condition: [DiskPressure]. ", "", "", v1.FailureEvicted},
		"the pod's own storage limit":   {"Evicted", "Pod ephemeral local storage usage exceeds the total limit of containers 1Gi. ", "", "", ""},
		"a shutdown":                    {"Terminated", "Pod was terminated in response to imminent node shutdown.", "TerminationByKubelet", "Pod was terminated in response to imminent node shutdown.", v1.FailureNodeShutdown},
		"a shutdown, without condition": {"Terminated", "Pod was terminated in response to imminent node shutdown.", "", "", v1.FailureNodeShutdown},
		"its own failure":               {"Error", "exit 1", "", "", ""},
		"its own deadline":              {"DeadlineExceeded", "Pod was active on the node longer than the specified deadline", "", "", ""},
		"nothing recorded":              {"", "", "", "", ""},
		"a reason nobody knows":         {"", "", "SomethingElse", "x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := &v1.WorkloadPod{EndTime: "2027-01-08T08:00:00", FailedMessage: tc.reason}
			if tc.message != "" {
				p.FailedMessage += ", " + tc.message
			}
			appendPodDisruption(p, formatDisruptionTarget(&corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
				Reason: tc.disruption, Message: tc.disruptionMessage, LastTransitionTime: metav1.NewTime(at)}))
			if tc.disruption == "" {
				p.FailedMessage = tc.reason
				if tc.message != "" {
					p.FailedMessage += ", " + tc.message
				}
			}
			end, ok := PlatformEnd(p)
			assert.Equal(t, ok, tc.want != "")
			assert.Equal(t, end.Cause, tc.want)
			if ok {
				assert.Assert(t, end.Time.Equal(at), "%s", end.Time)
			}
		})
	}
	// The end of an earlier pod of the same name is not this one's.
	_, ok := PlatformEnd(&v1.WorkloadPod{FailedMessage: earlierPodPrefix + "DisruptionTarget: PreemptionByScheduler (2027-01-08T08:00:00): x"})
	assert.Assert(t, !ok)
}

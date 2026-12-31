/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// PodEnd is why the platform ended a pod, and when; the time is zero when it was not recorded.
type PodEnd struct {
	Cause   v1.FailureCause
	Time    time.Time
	Message string
}

// Pressure on its node, as the kubelet words it in the message of the pods it evicts. A pod that used more storage than
// its own limit is evicted too, with another message and without a DisruptionTarget condition: that is its own doing.
var nodePressureMessages = []string{"The node was low on resource", "The node had condition"}

// recordedTime reads a time of a pod's record, which has no zone and is written in this process's; zero when there is none.
func recordedTime(s string) time.Time {
	t, _ := time.ParseInLocation(timeutil.TimeRFC3339Short, s, time.Local)
	return t
}

// PlatformEnd reads why the platform ended a pod from its record; false when the pod ended on its own. The record holds
// the pod's reason and message, and the DisruptionTarget condition the control plane or the kubelet set (podDisruption).
// The causes are those of dataplane-api's stop kinds, where a pod removed for a taint of its node counts as a lost node.
func PlatformEnd(p *v1.WorkloadPod) (PodEnd, bool) {
	reason := p.FailedMessage
	own, _ := podDisruptions(reason)
	if own != "" {
		reason = strings.TrimSuffix(reason[:strings.Index(reason, own)], partSeparator)
	}
	status, _, _ := strings.Cut(reason, ", ")
	underPressure := func(s string) bool {
		for _, m := range nodePressureMessages {
			if strings.Contains(s, m) {
				return true
			}
		}
		return false
	}
	if own == "" {
		end := PodEnd{Message: reason}
		end.Time = recordedTime(p.EndTime)
		switch {
		case status == "Preempted":
			end.Cause = v1.FailurePreempted
		case status == "NodeLost":
			end.Cause = v1.FailureNodeLost
		case status == "Evicted" && underPressure(reason):
			end.Cause = v1.FailureEvicted
		case status == "NodeShutdown" || status == "Terminated" && strings.Contains(reason, "node shutdown"):
			end.Cause = v1.FailureNodeShutdown
		default:
			return PodEnd{}, false
		}
		return end, true
	}
	head, message, _ := strings.Cut(strings.TrimPrefix(own, disruptionTargetPrefix), ": ")
	disruption, at, _ := strings.Cut(strings.TrimSuffix(head, ")"), " (")
	end := PodEnd{Message: message}
	end.Time = recordedTime(at)
	switch disruption {
	case corev1.PodReasonPreemptionByScheduler, "PreemptionByKubeScheduler":
		end.Cause = v1.FailurePreempted
	case "EvictionByEvictionAPI":
		end.Cause = v1.FailureEvicted
	case "DeletionByTaintManager", "DeletionByPodGC":
		end.Cause = v1.FailureNodeLost
	case corev1.PodReasonTerminationByKubelet:
		end.Cause = v1.FailureNodeShutdown
		if status == "Evicted" || underPressure(message) {
			end.Cause = v1.FailureEvicted
		}
	default:
		return PodEnd{}, false
	}
	return end, true
}

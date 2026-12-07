/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	// stopEventReason is the reason of the event written on a pod of a workload that SaFE stopped for a stop
	// reason without its own event reason.
	stopEventReason = "WorkloadStopped"
	// stopEventComponent is the reporting component of those events.
	stopEventComponent = "primus-safe-job-manager"
)

const (
	// stopReasonDeleted is the stop reason of a workload deleted before its phase ended without a stop reason.
	stopReasonDeleted jobutils.StopReason = "deleted"
	// stopReasonEnded is the stop reason of a workload deleted after its phase ended without a stop reason.
	stopReasonEnded jobutils.StopReason = "ended"
)

// stopEventReasons maps a stop reason to the reason of its stop events.
var stopEventReasons = map[jobutils.StopReason]string{
	jobutils.StopReasonLowUtilization: "LowUtilizationReclaimed",
	jobutils.StopReasonTimeout:        "TimedOut",
	jobutils.StopReasonManual:         "StoppedByUser",
	jobutils.StopReasonOwnerCascade:   "OwnerEnded",
	stopReasonDeleted:                 "WorkloadDeleted",
	stopReasonEnded:                   "WorkloadEnded",
}

// eventReasonOf returns the event reason of a stop reason, or stopEventReason for one without its own.
func eventReasonOf(reason string) string {
	if eventReason, ok := stopEventReasons[jobutils.StopReason(reason)]; ok {
		return eventReason
	}
	return stopEventReason
}

// stopEventsTimeout bounds the whole recording of the stop events of one workload, so that a stalled
// request cannot hold the deletion. It is a variable so that tests can shorten it.
var stopEventsTimeout = 10 * time.Second

// recordStopEvents writes one event on each data plane pod of a workload that SaFE removes, stating the stop
// reason, the stop message and the workload, so that the cause outlives the pod. A workload without a stop
// reason annotation gets stopReasonDeleted, or stopReasonEnded once its phase has ended, and then only its pods
// that have not terminated get an event. The pods are listed again on every call, across all namespaces, and an
// event that exists already is kept, so a pod created after an earlier call is covered.
// It is best effort: a failure or a timeout is logged and never blocks the removal of the workload.
func (r *SchedulerReconciler) recordStopEvents(ctx context.Context, clientSets *syncer.ClusterClientSets,
	workload *v1.Workload) {
	if clientSets == nil || clientSets.ClientFactory() == nil || clientSets.ClientFactory().ClientSet() == nil {
		return
	}
	reason := v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation)
	inferred := reason == ""
	if inferred {
		reason = string(stopReasonDeleted)
		if v1.IsWorkloadPhaseEnded(workload.Status.Phase) {
			reason = string(stopReasonEnded)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, stopEventsTimeout)
	defer cancel()
	clientSet := clientSets.ClientFactory().ClientSet()
	pods, err := clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{v1.WorkloadIdLabel: workload.Name}).String(),
	})
	if err != nil {
		klog.ErrorS(err, "failed to list the pods to record the stop reason", "workload", workload.Name)
		return
	}
	message := fmt.Sprintf("workload=%s stopReason=%s", workload.Name, reason)
	if cond := meta.FindStatusCondition(workload.Status.Conditions, string(v1.AdminStopped)); cond != nil &&
		cond.Message != "" {
		message += ": " + cond.Message
	}
	for i := range pods.Items {
		if inferred && (pods.Items[i].Status.Phase == corev1.PodSucceeded || pods.Items[i].Status.Phase == corev1.PodFailed) {
			continue
		}
		event := newStopEvent(&pods.Items[i], eventReasonOf(reason), message)
		_, err = clientSet.CoreV1().Events(event.Namespace).Create(ctx, event, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			klog.ErrorS(err, "failed to record the stop reason on a pod",
				"workload", workload.Name, "pod", pods.Items[i].Name)
		}
	}
}

// recordChildStopEvents records the stop reason on the pods of a child workload that was stopped without being
// deleted, in its own cluster.
func (r *SchedulerReconciler) recordChildStopEvents(ctx context.Context, child *v1.Workload) {
	if r.clusterClientSets == nil || v1.GetAnnotation(child, v1.WorkloadStopReasonAnnotation) == "" {
		return
	}
	clientSets, err := syncer.GetClusterClientSets(r.clusterClientSets, v1.GetClusterId(child))
	if err != nil {
		klog.ErrorS(err, "failed to get the cluster to record the stop reason", "workload", child.Name)
		return
	}
	r.recordStopEvents(ctx, clientSets, child)
}

// newStopEvent returns the event of a pod that SaFE stops. Its name follows the pod and its uid, so writing
// it again for the same pod is refused as already existing.
func newStopEvent(pod *corev1.Pod, reason, message string) *corev1.Event {
	uid := strings.ReplaceAll(string(pod.UID), "-", "")
	if len(uid) > 12 {
		uid = uid[:12]
	}
	now := metav1.NewTime(time.Now().UTC())
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s.stopped.%s", pod.Name, uid), Namespace: pod.Namespace},
		InvolvedObject: corev1.ObjectReference{
			Kind:       "Pod",
			APIVersion: "v1",
			Namespace:  pod.Namespace,
			Name:       pod.Name,
			UID:        pod.UID,
		},
		Type:           corev1.EventTypeNormal,
		Reason:         reason,
		Message:        message,
		Source:         corev1.EventSource{Component: stopEventComponent},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
}

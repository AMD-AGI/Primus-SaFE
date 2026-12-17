/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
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

// sandboxKilledMessage is the message of the AdminStopped condition of a sandbox that its user killed.
const sandboxKilledMessage = "the sandbox is killed by its user"

// stopEventReasons maps a stop reason to the reason of its stop events.
var stopEventReasons = map[jobutils.StopReason]string{
	jobutils.StopReasonLowUtilization: "LowUtilizationReclaimed",
	jobutils.StopReasonTimeout:        "TimedOut",
	jobutils.StopReasonPendingTimeout: "PendingTimedOut",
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

const (
	// stopActorPlatform is the actor of a stop that SaFE decided.
	stopActorPlatform = "platform"
	// stopActorUserPrefix prefixes the user id in the actor of a manual stop.
	stopActorUserPrefix = "user:"
)

// stopActorOf returns who stopped the workload: user:<user id> for a manual stop whose user is recorded, and
// platform for a stop SaFE decided. It returns nothing when the actor is not known: a manual stop without a
// user, a workload deleted without a reason, and one that ended by itself before it was deleted, whether a user
// or the TTL cleanup deleted it.
func stopActorOf(workload *v1.Workload, reason string) string {
	switch jobutils.StopReason(reason) {
	case jobutils.StopReasonManual:
		if user := v1.GetAnnotation(workload, v1.WorkloadStoppedByAnnotation); user != "" {
			return stopActorUserPrefix + user
		}
		return ""
	case stopReasonDeleted, stopReasonEnded:
		return ""
	default:
		return stopActorPlatform
	}
}

// stopEventMessage returns the message of a stop event:
//
//	workload=<id> stopReason=<reason>[ actor=<actor>][: <message of the AdminStopped condition>]
//
// The fields are space separated key=value pairs, and end at the first ": " that is not inside a quoted value. A
// value that holds a space, a quote, a backslash or a character that is not printable is written as a Go quoted
// string, so a ": " in a value is always inside quotes.
func stopEventMessage(workload *v1.Workload, reason string) string {
	message := fmt.Sprintf("workload=%s stopReason=%s", workload.Name, reason)
	if actor := stopActorOf(workload, reason); actor != "" {
		message += " actor=" + quoteEventField(actor)
	}
	if cond := meta.FindStatusCondition(workload.Status.Conditions, string(v1.AdminStopped)); cond != nil &&
		cond.Message != "" {
		message += ": " + cond.Message
	}
	return message
}

// quoteEventField returns value as is, or Go quoted when it would not read back as one key=value field.
func quoteEventField(value string) string {
	if strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '\\' || !unicode.IsPrint(r)
	}) < 0 {
		return value
	}
	return strconv.Quote(value)
}

// markSandboxKilled adds the AdminStopped condition to a sandbox that is deleted with the manual stop reason, had
// not ended, and has no such condition. A conflict is returned so that the deletion is retried; any other failure
// is logged and does not block the deletion, and the condition is kept on the given workload.
func (r *SchedulerReconciler) markSandboxKilled(ctx context.Context, workload *v1.Workload) error {
	if !commonworkload.IsSandBox(workload) || v1.IsWorkloadPhaseEnded(workload.Status.Phase) ||
		v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation) != string(jobutils.StopReasonManual) ||
		meta.FindStatusCondition(workload.Status.Conditions, string(v1.AdminStopped)) != nil {
		return nil
	}
	conditions := append([]metav1.Condition{}, workload.Status.Conditions...)
	meta.SetStatusCondition(&conditions, metav1.Condition{
		Type:    string(v1.AdminStopped),
		Status:  metav1.ConditionTrue,
		Reason:  commonworkload.GenerateDispatchReason(v1.GetWorkloadDispatchCnt(workload)),
		Message: sandboxKilledMessage,
	})
	err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, workload, map[string]any{"conditions": conditions})
	if apierrors.IsConflict(err) {
		return err
	}
	if err != nil {
		klog.ErrorS(err, "failed to record the kill of the sandbox", "workload", workload.Name)
		workload.Status.Conditions = conditions
	}
	return nil
}

// stopEventsTimeout bounds the whole recording of the stop events of one workload, so that a stalled
// request cannot hold the deletion. It is a variable so that tests can shorten it.
var stopEventsTimeout = 10 * time.Second

// recordStopEvents writes one event on each data plane pod of a workload that SaFE removes, stating the stop
// reason, who stopped it, the stop message and the workload (see stopEventMessage), so that the cause outlives
// the pod. A workload without a stop reason annotation gets stopReasonDeleted, or stopReasonEnded once its phase
// has ended, and then only its pods that have not terminated get an event. The pods are listed again on every call, across all namespaces, and an
// event that exists already is kept, so a pod created after an earlier call is covered.
// It is best effort: a failure or a timeout is logged and never blocks the removal of the workload.
// Every call is counted by outcome and every pod by result (safe_stop_event_runs_total, safe_stop_events_total),
// and a call that records or fails anything logs one summary line, so a cluster that stops getting its events
// shows without reading each pod.
func (r *SchedulerReconciler) recordStopEvents(ctx context.Context, clientSets *syncer.ClusterClientSets,
	workload *v1.Workload) {
	cluster := stopEventCluster(clientSets, workload)
	if clientSets == nil || clientSets.ClientFactory() == nil || clientSets.ClientFactory().ClientSet() == nil {
		jmmetrics.StopEventRunsTotal.WithLabelValues(cluster, jmmetrics.StopEventRunNoClient).Inc()
		klog.ErrorS(nil, "no client for the data-plane cluster, the stop reason is not recorded",
			"workload", workload.Name, "cluster", cluster)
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
		jmmetrics.StopEventRunsTotal.WithLabelValues(cluster, jmmetrics.StopEventRunListFailed).Inc()
		klog.ErrorS(err, "failed to list the pods to record the stop reason", "workload", workload.Name,
			"cluster", cluster)
		return
	}
	if len(pods.Items) == 0 {
		jmmetrics.StopEventRunsTotal.WithLabelValues(cluster, jmmetrics.StopEventRunNoPods).Inc()
		klog.V(4).InfoS("no data-plane pod to record the stop reason on", "workload", workload.Name,
			"cluster", cluster, "stopReason", reason)
		return
	}
	message := stopEventMessage(workload, reason)
	eventReason := eventReasonOf(reason)
	counts := map[string]int{}
	for i := range pods.Items {
		result := r.recordStopEvent(ctx, clientSet, workload, &pods.Items[i], inferred, eventReason, message)
		counts[result]++
		jmmetrics.StopEventsTotal.WithLabelValues(cluster, eventReason, result).Inc()
	}
	jmmetrics.StopEventRunsTotal.WithLabelValues(cluster, jmmetrics.StopEventRunRecorded).Inc()
	// A call that only finds the events already there, as the retries of one removal do, is not worth a line.
	verbosity := klog.Level(4)
	if counts[jmmetrics.StopEventCreated] > 0 || counts[jmmetrics.StopEventFailed] > 0 {
		verbosity = 0
	}
	klog.V(verbosity).InfoS("recorded the stop reason on the data-plane pods of a workload",
		"workload", workload.Name, "cluster", cluster, "stopReason", reason, "inferred", inferred,
		"pods", len(pods.Items), "created", counts[jmmetrics.StopEventCreated],
		"exists", counts[jmmetrics.StopEventExists], "skipped", counts[jmmetrics.StopEventSkipped],
		"failed", counts[jmmetrics.StopEventFailed])
}

// recordStopEvent writes the stop event of one pod and returns its result for the metric: skipped for a pod
// that had terminated when the stop reason was inferred, created, exists when the event was written earlier,
// or failed.
func (r *SchedulerReconciler) recordStopEvent(ctx context.Context, clientSet kubernetes.Interface,
	workload *v1.Workload, pod *corev1.Pod, inferred bool, eventReason, message string) string {
	if inferred && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed) {
		return jmmetrics.StopEventSkipped
	}
	event := newStopEvent(pod, eventReason, message)
	_, err := clientSet.CoreV1().Events(event.Namespace).Create(ctx, event, metav1.CreateOptions{})
	switch {
	case err == nil:
		return jmmetrics.StopEventCreated
	case apierrors.IsAlreadyExists(err):
		return jmmetrics.StopEventExists
	default:
		klog.ErrorS(err, "failed to record the stop reason on a pod", "workload", workload.Name, "pod", pod.Name)
		return jmmetrics.StopEventFailed
	}
}

// stopEventCluster is the data-plane cluster a workload's stop events are counted under: the name of the
// client's cluster, or the workload's cluster id when there is no client.
func stopEventCluster(clientSets *syncer.ClusterClientSets, workload *v1.Workload) string {
	if clientSets != nil && clientSets.ClientFactory() != nil && clientSets.ClientFactory().Name() != "" {
		return clientSets.ClientFactory().Name()
	}
	return v1.GetClusterId(workload)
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

// podCountRetention is how long a counted pod is remembered. A pod is seen
// going for as long as it terminates, which the force delete bounds to a few
// minutes.
const podCountRetention = time.Hour

// podCountSet remembers the pods a counter has counted, so that a pod the
// handler sees going several times, through its deleting updates, its delete
// and the retries of either, is counted once.
type podCountSet struct {
	seen sync.Map
	// lastPrune is the unix second of the last pass that dropped expired entries.
	lastPrune atomic.Int64
}

// first reports whether key is seen for the first time, and remembers it.
func (s *podCountSet) first(key string, now time.Time) bool {
	if _, loaded := s.seen.LoadOrStore(key, now); loaded {
		return false
	}
	last := s.lastPrune.Load()
	if now.Unix()-last >= int64(podCountRetention/time.Second) && s.lastPrune.CompareAndSwap(last, now.Unix()) {
		s.seen.Range(func(k, v any) bool {
			if at, ok := v.(time.Time); ok && now.Sub(at) > podCountRetention {
				s.seen.Delete(k)
			}
			return true
		})
	}
	return true
}

// podCountKey identifies one pod for one counter.
func podCountKey(counter, cluster, namespace, name, uid string) string {
	return counter + "|" + cluster + "|" + namespace + "|" + name + "|" + uid
}

// isExternalWorkspaceName reports whether the named workspace draws capacity
// from an external provider, see v1.IsExternalWorkspace. A pod's namespace is
// its workspace.
func (r *SyncerReconciler) isExternalWorkspaceName(ctx context.Context, name string) bool {
	if name == "" {
		return false
	}
	workspace := &v1.Workspace{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, workspace); err != nil {
		klog.V(4).InfoS("cannot read workspace of pod", "workspace", name, "err", err)
		return false
	}
	return v1.IsExternalWorkspace(workspace)
}

// countExternalDisruption counts a pod of an external workload that goes with
// a status.reason or a DisruptionTarget condition. It runs for every workload
// kind and records nothing on the workload.
func (r *SyncerReconciler) countExternalDisruption(ctx context.Context,
	adminWorkload *v1.Workload, message *resourceMessage) {
	cause := disruptionCause(message.disruption)
	if message.podReason == "" && cause == "" {
		return
	}
	workspace := adminWorkload.Spec.Workspace
	if !r.isExternalWorkspaceName(ctx, workspace) {
		return
	}
	key := podCountKey("disruption", message.cluster, message.namespace, message.name, string(message.uid))
	if !r.externalPodCounts.first(key, time.Now()) {
		return
	}
	jmmetrics.IncExternalDisruption(message.cluster, workspace, message.podReason, cause)
}

// observeExternalPodDeleted records how long an external pod that is gone
// took to go after its deletion was requested.
func (r *SyncerReconciler) observeExternalPodDeleted(ctx context.Context, message *resourceMessage) {
	if message == nil || message.deleteRequestedAt.IsZero() {
		return
	}
	if !r.isExternalWorkspaceName(ctx, message.namespace) {
		return
	}
	now := time.Now()
	key := podCountKey("deleted", message.cluster, message.namespace, message.name, string(message.uid))
	if !r.externalPodCounts.first(key, now) {
		return
	}
	jmmetrics.ObserveExternalPodDelete(message.cluster, now.Sub(message.deleteRequestedAt))
}

// countExternalForceDelete counts an external pod the syncer force-deleted.
func (r *SyncerReconciler) countExternalForceDelete(ctx context.Context,
	obj *unstructured.Unstructured, cluster string) {
	if !r.isExternalWorkspaceName(ctx, obj.GetNamespace()) {
		return
	}
	key := podCountKey("force-delete", cluster, obj.GetNamespace(), obj.GetName(), string(obj.GetUID()))
	if !r.externalPodCounts.first(key, time.Now()) {
		return
	}
	jmmetrics.IncExternalPodForceDelete(cluster)
}

// podReasonOf returns the status.reason of an unstructured pod, "" when unset.
func podReasonOf(obj *unstructured.Unstructured) string {
	reason, _, _ := unstructured.NestedString(obj.Object, "status", "reason")
	return reason
}

// podDeleteRequestedAt returns when the deletion of an unstructured pod was
// requested: its deletionTimestamp less the grace period it was given. Zero
// when the pod is not being deleted.
func podDeleteRequestedAt(obj *unstructured.Unstructured) time.Time {
	ts := obj.GetDeletionTimestamp()
	if ts == nil {
		return time.Time{}
	}
	at := ts.Time
	if grace := obj.GetDeletionGracePeriodSeconds(); grace != nil {
		at = at.Add(-time.Duration(*grace) * time.Second)
	}
	return at
}

// disruptionCause returns the reason of a DisruptionTarget condition rendered
// by formatDisruptionTarget, "" when there is none.
func disruptionCause(disruption string) string {
	rest, ok := strings.CutPrefix(disruption, disruptionTargetPrefix)
	if !ok {
		return ""
	}
	if end := strings.IndexAny(rest, " :"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

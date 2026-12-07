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
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// podCountRetention is how long an entry of a pod that is no longer in the
// informer cache is kept after the pod was last seen.
const podCountRetention = time.Hour

// podKey identifies one pod for one use of a podCountSet.
type podKey struct {
	use, cluster, namespace, name, uid string
}

// podEntry is what a podCountSet holds for one key.
type podEntry struct {
	mu       sync.Mutex
	lastSeen time.Time
	// at is the earliest time noted for the key, see podCountSet.earliest.
	at time.Time
}

// podPresence reports whether the pod of a key is still in the informer cache.
type podPresence func(key podKey) bool

// podCountSet remembers the pods a counter has counted, so that a pod the
// handler sees going several times, through its deleting updates, its delete
// and the retries of either, is counted once. A pod can stay while it
// terminates for as long as a finalizer holds it, so an entry is dropped only
// once its pod has left the informer cache and has not been seen for
// podCountRetention.
type podCountSet struct {
	seen sync.Map
	// lastPrune is the unix second of the last pass that dropped expired entries.
	lastPrune atomic.Int64
}

// entry returns the entry of key, created reports whether it was just made.
func (s *podCountSet) entry(key podKey, now time.Time) (e *podEntry, created bool) {
	v, loaded := s.seen.LoadOrStore(key, &podEntry{lastSeen: now})
	e = v.(*podEntry)
	if loaded {
		e.mu.Lock()
		if now.After(e.lastSeen) {
			e.lastSeen = now
		}
		e.mu.Unlock()
		return e, false
	}
	return e, true
}

// first reports whether key is seen for the first time, and remembers it. It
// runs on the workers that handle messages, which also prune the set.
func (s *podCountSet) first(key podKey, now time.Time, present podPresence) bool {
	_, created := s.entry(key, now)
	if created {
		s.prune(now, present)
	}
	return created
}

// earliest notes at for key and returns the earliest time noted for it; a zero
// at notes nothing. It never prunes, as it also runs in informer event
// handlers.
func (s *podCountSet) earliest(key podKey, at, now time.Time) time.Time {
	e, _ := s.entry(key, now)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !at.IsZero() && (e.at.IsZero() || at.Before(e.at)) {
		e.at = at
	}
	return e.at
}

// prune drops, at most once per podCountRetention, the entries not seen for
// podCountRetention whose pod is no longer present.
func (s *podCountSet) prune(now time.Time, present podPresence) {
	last := s.lastPrune.Load()
	if now.Unix()-last < int64(podCountRetention/time.Second) || !s.lastPrune.CompareAndSwap(last, now.Unix()) {
		return
	}
	s.seen.Range(func(k, v any) bool {
		e := v.(*podEntry)
		e.mu.Lock()
		idle := now.Sub(e.lastSeen)
		e.mu.Unlock()
		if idle > podCountRetention && (present == nil || !present(k.(podKey))) {
			s.seen.Delete(k)
		}
		return true
	})
}

// forgetCluster drops the entries of a cluster.
func (s *podCountSet) forgetCluster(cluster string) {
	s.seen.Range(func(k, _ any) bool {
		if k.(podKey).cluster == cluster {
			s.seen.Delete(k)
		}
		return true
	})
}

// isPodCached reports whether the pod of key is in the informer cache of its
// cluster with the same uid. When the cache cannot be read, as while the
// client of the cluster is rebuilt and its informers restart, it reports true,
// so the entry is kept; the entries of a removed cluster are dropped with it.
func (r *SyncerReconciler) isPodCached(key podKey) bool {
	if r.clusterClientSets == nil {
		return false
	}
	clientSets, err := GetClusterClientSets(r.clusterClientSets, key.cluster)
	if err != nil {
		return true
	}
	informer, err := clientSets.GetResourceInformer(r.ctx, podResourceGVK)
	if err != nil {
		return true
	}
	obj, err := jobutils.GetObjectByInformer(informer, key.name, key.namespace)
	if err != nil {
		return true
	}
	return obj != nil && string(obj.GetUID()) == key.uid
}

// countPodOnce reports whether the pod is counted by use for the first time.
func (r *SyncerReconciler) countPodOnce(use, cluster, namespace, name string, uid apitypes.UID) bool {
	key := podKey{use: use, cluster: cluster, namespace: namespace, name: name, uid: string(uid)}
	return r.externalPodCounts.first(key, time.Now(), r.isPodCached)
}

// noteExternalPodDeleteRequest remembers, on the worker that handles a pod
// message, the earliest deletion request seen for a pod of an external
// workspace. A later delete with a shorter grace period, such as the force
// delete, moves the deletion metadata; the queue keeps the earliest request of
// the messages it merges (mergeResourceMessage), and this keeps it across the
// messages handled one by one.
func (r *SyncerReconciler) noteExternalPodDeleteRequest(ctx context.Context, message *resourceMessage) {
	if message == nil || message.gvk.Kind != common.PodKind || message.deleteRequestedAt.IsZero() {
		return
	}
	if !r.isExternalWorkspaceName(ctx, message.namespace) {
		return
	}
	r.earliestDeleteRequest(message, message.deleteRequestedAt)
}

// earliestDeleteRequest notes at as a deletion request of the pod of message
// and returns the earliest one noted.
func (r *SyncerReconciler) earliestDeleteRequest(message *resourceMessage, at time.Time) time.Time {
	key := podKey{use: "delete-request", cluster: message.cluster,
		namespace: message.namespace, name: message.name, uid: string(message.uid)}
	return r.externalPodCounts.earliest(key, at, time.Now())
}

// addResourceMessage queues a message from the informers of a cluster. It runs
// in their event handlers, so it reads nothing that could block delivery.
func (r *SyncerReconciler) addResourceMessage(message *resourceMessage) {
	r.Add(message)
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

// countExternalDisruption counts a pod of an external workload that went with
// a DisruptionTarget condition whose status is True (see disruptionTargetOf).
// status.reason is free text and only labels the count. The pod is counted on
// its delete event, which carries its final status, so a field written by a
// later update than the condition is not missed. It runs for every workload
// kind and records nothing on the workload.
func (r *SyncerReconciler) countExternalDisruption(ctx context.Context,
	adminWorkload *v1.Workload, message *resourceMessage) {
	if message.action != ResourceDel || message.disruption == "" {
		return
	}
	cause := disruptionCause(message.disruption)
	workspace := adminWorkload.Spec.Workspace
	if !r.isExternalWorkspaceName(ctx, workspace) {
		return
	}
	if !r.countPodOnce("disruption", message.cluster, message.namespace, message.name, message.uid) {
		return
	}
	jmmetrics.IncExternalDisruption(message.cluster, workspace, message.podReason, cause)
}

// observeExternalPodDeleted records how long an external pod that is gone
// took to go after its deletion was first requested: until its delete event
// arrived, so the time the message waited in the queue or for retries is not
// added.
func (r *SyncerReconciler) observeExternalPodDeleted(ctx context.Context, message *resourceMessage) {
	if message == nil || message.goneAt.IsZero() {
		return
	}
	if !r.isExternalWorkspaceName(ctx, message.namespace) {
		return
	}
	requestedAt := r.earliestDeleteRequest(message, message.deleteRequestedAt)
	if requestedAt.IsZero() {
		return
	}
	if !r.countPodOnce("deleted", message.cluster, message.namespace, message.name, message.uid) {
		return
	}
	jmmetrics.ObserveExternalPodDelete(message.cluster, message.goneAt.Sub(requestedAt))
}

// recordReplacedExternalPod records the end of a pod that a pod of the same
// name has replaced in the informer cache, before the handler leaves the
// replacement alone: the old pod is gone, and it is counted as a disruption
// by the same rule as countExternalDisruption.
func (r *SyncerReconciler) recordReplacedExternalPod(ctx context.Context, message *resourceMessage) {
	r.observeExternalPodDeleted(ctx, message)
	if message.action != ResourceDel || message.disruption == "" {
		return
	}
	if !r.isExternalWorkspaceName(ctx, message.namespace) {
		return
	}
	if !r.countPodOnce("disruption", message.cluster, message.namespace, message.name, message.uid) {
		return
	}
	jmmetrics.IncExternalDisruption(message.cluster, message.namespace, message.podReason,
		disruptionCause(message.disruption))
}

// countExternalForceDelete counts an external pod the syncer force-deleted.
func (r *SyncerReconciler) countExternalForceDelete(ctx context.Context,
	obj *unstructured.Unstructured, cluster string) {
	if !r.isExternalWorkspaceName(ctx, obj.GetNamespace()) {
		return
	}
	if !r.countPodOnce("force-delete", cluster, obj.GetNamespace(), obj.GetName(), obj.GetUID()) {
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

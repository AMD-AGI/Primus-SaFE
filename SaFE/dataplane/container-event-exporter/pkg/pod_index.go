/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

const (
	// deletedPodTTL is how long a deleted pod is kept, so that a "Deleted pod" event, which the controller writes
	// once the pod may already be gone, still finds its uid.
	deletedPodTTL = 15 * time.Minute
	// podClockSkew is how far after the event time a pod may have been created and still be the one the event
	// names: the event time and the creation time are both control plane clocks.
	podClockSkew = 2 * time.Second
	// podSyncTimeout bounds the wait for the first list of pods, so that a missing permission or a slow list
	// does not hold the events.
	podSyncTimeout = 30 * time.Second
)

// podRecord is one pod of a name.
type podRecord struct {
	uid     string
	created time.Time
	// terminating: the pod has a deletion timestamp.
	terminating bool
	// deletedAt is when the pod was seen deleted, zero while it exists.
	deletedAt time.Time
}

// gone reports whether the pod is deleted or being deleted.
func (r podRecord) gone() bool {
	return r.terminating || !r.deletedAt.IsZero()
}

// podIndex keeps the uid of the pods by namespace and name, live ones and those deleted in the last
// deletedPodTTL, from a watch of the pods' metadata.
type podIndex struct {
	mu        sync.Mutex
	pods      map[string][]podRecord
	now       func() time.Time
	lastPrune time.Time
	factories []metadatainformer.SharedInformerFactory
}

func newPodIndex() *podIndex {
	return &podIndex{pods: map[string][]podRecord{}, now: time.Now}
}

func podKey(namespace, name string) string {
	return namespace + "/" + name
}

// upsert records a pod that exists. Another live pod of the same name was deleted without the watch seeing it.
func (x *podIndex) upsert(pod metav1.Object) {
	x.mu.Lock()
	defer x.mu.Unlock()
	key := podKey(pod.GetNamespace(), pod.GetName())
	records := x.pods[key]
	found := false
	for i := range records {
		switch {
		case records[i].uid == string(pod.GetUID()):
			records[i].created = pod.GetCreationTimestamp().Time
			records[i].terminating = pod.GetDeletionTimestamp() != nil
			records[i].deletedAt = time.Time{}
			found = true
		case records[i].deletedAt.IsZero():
			records[i].deletedAt = x.now()
		}
	}
	if !found {
		records = append(records, podRecord{uid: string(pod.GetUID()), created: pod.GetCreationTimestamp().Time,
			terminating: pod.GetDeletionTimestamp() != nil})
	}
	x.pods[key] = records
}

// remove records that a pod was deleted.
func (x *podIndex) remove(pod metav1.Object) {
	x.mu.Lock()
	defer x.mu.Unlock()
	key := podKey(pod.GetNamespace(), pod.GetName())
	records := x.pods[key]
	for i := range records {
		if records[i].uid == string(pod.GetUID()) {
			if records[i].deletedAt.IsZero() {
				records[i].deletedAt = x.now()
			}
			return
		}
	}
	x.pods[key] = append(records, podRecord{uid: string(pod.GetUID()), created: pod.GetCreationTimestamp().Time,
		deletedAt: x.now()})
}

// prune forgets the pods deleted longer than deletedPodTTL ago, at most once a minute.
func (x *podIndex) prune() {
	x.mu.Lock()
	defer x.mu.Unlock()
	now := x.now()
	if now.Sub(x.lastPrune) < time.Minute {
		return
	}
	x.lastPrune = now
	for key, records := range x.pods {
		kept := records[:0]
		for _, r := range records {
			if r.deletedAt.IsZero() || now.Sub(r.deletedAt) < deletedPodTTL {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(x.pods, key)
		} else {
			x.pods[key] = kept
		}
	}
}

// lookup returns the uid of the pod of that name that a controller event at time at names: the one created
// last, no later than at plus podClockSkew. For a deletion, a pod that is deleted or being deleted comes
// first. Empty when no pod fits.
func (x *podIndex) lookup(namespace, name string, at time.Time, action podAction) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	var best podRecord
	found, bestGone := false, false
	for _, r := range x.pods[podKey(namespace, name)] {
		if r.created.After(at.Add(podClockSkew)) {
			continue
		}
		gone := action == podDeleted && r.gone()
		if !found || (gone && !bestGone) || (gone == bestGone && r.created.After(best.created)) {
			best, found, bestGone = r, true, gone
		}
	}
	return best.uid
}

// resolve fills the pod uid of the controller events of a batch that name a pod without one.
func (x *podIndex) resolve(events []ContainerEvent) {
	x.prune()
	for i := range events {
		e := &events[i]
		if e.podLookup == podNotNamed || e.PodUID != "" || e.PodName == "" {
			continue
		}
		e.PodUID = x.lookup(e.Namespace, e.PodName, e.LastTimestamp, e.podLookup)
	}
}

// start watches the pods' metadata in each scope, "" for all namespaces, and waits up to podSyncTimeout for the
// first list.
func (x *podIndex) start(ctx context.Context, client metadata.Interface, scopes []string) {
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if pod, ok := obj.(metav1.Object); ok {
				x.upsert(pod)
			}
		},
		UpdateFunc: func(_, obj interface{}) {
			if pod, ok := obj.(metav1.Object); ok {
				x.upsert(pod)
			}
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if pod, ok := obj.(metav1.Object); ok {
				x.remove(pod)
			}
		},
	}
	var synced []cache.InformerSynced
	for _, ns := range scopes {
		factory := metadatainformer.NewFilteredSharedInformerFactory(client, 0, ns, nil)
		informer := factory.ForResource(corev1.SchemeGroupVersion.WithResource("pods")).Informer()
		if err := informer.SetTransform(podMetadataOnly); err != nil {
			klog.Errorf("Setting the pod transform for namespace %q: %v", ns, err)
		}
		if _, err := informer.AddEventHandler(handler); err != nil {
			klog.Errorf("Adding the pod handler for namespace %q: %v", ns, err)
		}
		synced = append(synced, informer.HasSynced)
		x.factories = append(x.factories, factory)
	}
	for _, f := range x.factories {
		f.Start(ctx.Done())
	}
	syncCtx, cancel := context.WithTimeout(ctx, podSyncTimeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), synced...) {
		klog.Warningf("Pods not listed within %s; controller events get their pod uid once they are", podSyncTimeout)
	}
}

// stop waits for the pod watches to end; the context given to start must be cancelled first.
func (x *podIndex) stop() {
	for _, f := range x.factories {
		f.Shutdown()
	}
}

// podMetadataOnly keeps of a pod only what the index reads, so the informer's cache stays small.
func podMetadataOnly(obj interface{}) (interface{}, error) {
	pod, ok := obj.(*metav1.PartialObjectMetadata)
	if !ok {
		return obj, nil
	}
	return &metav1.PartialObjectMetadata{
		TypeMeta: pod.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name:              pod.Name,
			Namespace:         pod.Namespace,
			UID:               pod.UID,
			ResourceVersion:   pod.ResourceVersion,
			CreationTimestamp: pod.CreationTimestamp,
			DeletionTimestamp: pod.DeletionTimestamp,
		},
	}, nil
}

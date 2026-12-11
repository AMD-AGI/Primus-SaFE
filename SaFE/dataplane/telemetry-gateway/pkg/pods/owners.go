/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/klog/v2"
)

const (
	// maxOwnerDepth bounds the owner walk: Pod -> ReplicaSet -> Deployment and
	// the like are two or three levels, an operator's own objects one or two more.
	maxOwnerDepth = 5
	// DefaultOwnerTTL is how long a read owner is kept. An object's owner does
	// not change, so it only bounds what a deleted owner costs in memory.
	DefaultOwnerTTL = 10 * time.Minute
	// failedOwnerTTL is how long an owner that could not be read is not read again.
	failedOwnerTTL = time.Minute
)

// MetadataGetter reads the metadata of one object.
type MetadataGetter interface {
	Get(ctx context.Context, apiVersion, kind, namespace, name string) (*metav1.PartialObjectMetadata, error)
}

// OwnerResolver walks a Pod's owner chain, reading only object metadata, and
// keeps what it read by owner uid.
type OwnerResolver struct {
	get MetadataGetter
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[types.UID]ownerEntry

	failures atomic.Uint64
}

type ownerEntry struct {
	owner   Owner
	next    *metav1.OwnerReference
	ok      bool
	expires time.Time
}

// NewOwnerResolver returns a resolver that reads owners through get and keeps
// each for ttl.
func NewOwnerResolver(get MetadataGetter, ttl time.Duration) *OwnerResolver {
	if ttl <= 0 {
		ttl = DefaultOwnerTTL
	}
	return &OwnerResolver{get: get, ttl: ttl, now: time.Now, entries: map[types.UID]ownerEntry{}}
}

// Failures is how many owner reads failed since the process started.
func (r *OwnerResolver) Failures() uint64 { return r.failures.Load() }

// Resolve walks pod's owner chain by controller owner, at most maxOwnerDepth
// levels. An owner that cannot be read ends the walk unresolved; it is still
// in the chain, with what its reference tells.
func (r *OwnerResolver) Resolve(ctx context.Context, pod *corev1.Pod) Chain {
	var chain Chain
	ref := controllerRef(pod.OwnerReferences)
	if ref == nil {
		chain.Resolved = true
		return chain
	}
	seen := map[types.UID]bool{}
	for depth := 0; depth < maxOwnerDepth; depth++ {
		if seen[ref.UID] {
			return chain
		}
		seen[ref.UID] = true
		e := r.lookup(ctx, *ref, pod.Namespace)
		chain.Owners = append(chain.Owners, e.owner)
		if !e.ok {
			return chain
		}
		if e.next == nil {
			chain.Resolved = true
			return chain
		}
		ref = e.next
	}
	return chain
}

// lookup reads the owner ref names, from the kept entries when it has one.
func (r *OwnerResolver) lookup(ctx context.Context, ref metav1.OwnerReference, namespace string) ownerEntry {
	now := r.now()
	r.mu.Lock()
	e, found := r.entries[ref.UID]
	r.mu.Unlock()
	if found && now.Before(e.expires) {
		return e
	}

	e = ownerEntry{owner: Owner{APIVersion: ref.APIVersion, Kind: ref.Kind, Name: ref.Name, UID: string(ref.UID)}}
	obj, err := r.get.Get(ctx, ref.APIVersion, ref.Kind, namespace, ref.Name)
	switch {
	case err != nil:
		r.failures.Add(1)
		klog.V(2).Infof("Reading owner %s %s/%s: %v", ref.Kind, namespace, ref.Name, err)
		e.expires = now.Add(failedOwnerTTL)
	case obj.UID != ref.UID:
		// The name now belongs to another object: the owner is gone.
		e.expires = now.Add(failedOwnerTTL)
	default:
		e.ok = true
		e.owner.Labels = obj.Labels
		e.owner.Annotations = obj.Annotations
		if e.owner.Labels == nil {
			e.owner.Labels = map[string]string{}
		}
		if next := controllerRef(obj.OwnerReferences); next != nil {
			n := *next
			e.next = &n
		}
		e.expires = now.Add(r.ttl)
	}

	r.mu.Lock()
	r.entries[ref.UID] = e
	r.mu.Unlock()
	return e
}

// Prune drops the expired entries.
func (r *OwnerResolver) Prune() {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for uid, e := range r.entries {
		if !now.Before(e.expires) {
			delete(r.entries, uid)
		}
	}
}

// podsFirst reads an owner that is a Pod from the Pods the informer holds, and any other owner, or a Pod it does not
// hold, through next. A LeaderWorkerSet's worker Pods are owned by a StatefulSet whose owner is the leader Pod, which
// carries the same labels, so the walk goes on through it without get on pods.
type podsFirst struct {
	pods listersv1.PodLister
	next MetadataGetter
}

func (g podsFirst) Get(ctx context.Context, apiVersion, kind, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	if apiVersion == "v1" && kind == "Pod" {
		if pod, err := g.pods.Pods(namespace).Get(name); err == nil {
			return &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
				ObjectMeta: *pod.ObjectMeta.DeepCopy()}, nil
		}
	}
	return g.next.Get(ctx, apiVersion, kind, namespace, name)
}

// clusterMetadata reads object metadata with the metadata client, mapping
// kinds to resources through discovery.
type clusterMetadata struct {
	client metadata.Interface
	mapper meta.ResettableRESTMapper
}

// NewMetadataGetter returns a MetadataGetter for the cluster cfg points at.
func NewMetadataGetter(cfg *rest.Config) (MetadataGetter, error) {
	client, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("metadata client: %w", err)
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("discovery client: %w", err)
	}
	return &clusterMetadata{client: client, mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc))}, nil
}

func (m *clusterMetadata) Get(ctx context.Context, apiVersion, kind, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, err
	}
	gk := schema.GroupKind{Group: gv.Group, Kind: kind}
	mapping, err := m.mapper.RESTMapping(gk, gv.Version)
	if meta.IsNoMatchError(err) {
		// A kind installed since discovery was read.
		m.mapper.Reset()
		mapping, err = m.mapper.RESTMapping(gk, gv.Version)
	}
	if err != nil {
		return nil, err
	}
	res := m.client.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		return res.Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	return res.Get(ctx, name, metav1.GetOptions{})
}

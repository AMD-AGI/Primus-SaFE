/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// fakeMetadata serves object metadata by kind/name and counts the reads.
type fakeMetadata struct {
	mu      sync.Mutex
	objects map[string]*metav1.PartialObjectMetadata
	reads   int
}

func (f *fakeMetadata) add(kind, name, uid string, owner *metav1.OwnerReference, labels map[string]string) {
	if f.objects == nil {
		f.objects = map[string]*metav1.PartialObjectMetadata{}
	}
	obj := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Labels: labels}}
	if owner != nil {
		obj.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	f.objects[kind+"/"+name] = obj
}

func (f *fakeMetadata) Get(_ context.Context, _, kind, _, name string) (*metav1.PartialObjectMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if obj, ok := f.objects[kind+"/"+name]; ok {
		return obj, nil
	}
	return nil, apierrors.NewForbidden(schema.GroupResource{Resource: kind}, name, nil)
}

func ref(kind, name, uid string) *metav1.OwnerReference {
	return &metav1.OwnerReference{APIVersion: "apps/v1", Kind: kind, Name: name, UID: types.UID(uid), Controller: &yes}
}

func podOwnedBy(owner *metav1.OwnerReference) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "team-a", UID: "pod-1"}}
	if owner != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return pod
}

func TestResolveWalksTheChainAndKeepsWhatItRead(t *testing.T) {
	get := &fakeMetadata{}
	get.add("ReplicaSet", "web-5d9", "rs-1", ref("Deployment", "web", "dep-1"), nil)
	get.add("Deployment", "web", "dep-1", nil, map[string]string{WorkloadIDLabel: "web"})
	r := NewOwnerResolver(get, time.Minute)
	pod := podOwnedBy(ref("ReplicaSet", "web-5d9", "rs-1"))

	chain := r.Resolve(context.Background(), pod)
	if !chain.Resolved || len(chain.Owners) != 2 || chain.TopKind() != "Deployment" ||
		chain.Owners[1].Labels[WorkloadIDLabel] != "web" || chain.Owners[0].Labels == nil {
		t.Fatalf("chain = %+v", chain)
	}
	r.Resolve(context.Background(), pod)
	if get.reads != 2 {
		t.Errorf("reads = %d, want 2: the second walk reads nothing", get.reads)
	}

	// Past the TTL the owners are read again.
	clock := time.Now().Add(2 * time.Minute)
	r.now = func() time.Time { return clock }
	r.Prune()
	r.Resolve(context.Background(), pod)
	if get.reads != 4 {
		t.Errorf("reads = %d, want 4 after the TTL", get.reads)
	}
}

// An owner that cannot be read (here: no RBAC for its kind) ends the walk
// unresolved, still naming the owner; it is not read again for a minute.
func TestResolveStopsAtAnOwnerItCannotRead(t *testing.T) {
	get := &fakeMetadata{}
	get.add("ReplicaSet", "web-5d9", "rs-1", ref("Deployment", "web", "dep-1"), nil)
	r := NewOwnerResolver(get, time.Hour)
	pod := podOwnedBy(ref("ReplicaSet", "web-5d9", "rs-1"))

	chain := r.Resolve(context.Background(), pod)
	if chain.Resolved || len(chain.Owners) != 2 || chain.Owners[1].UID != "dep-1" || chain.Owners[1].Labels != nil {
		t.Fatalf("chain = %+v", chain)
	}
	if r.Failures() != 1 {
		t.Errorf("failures = %d", r.Failures())
	}
	r.Resolve(context.Background(), pod)
	if get.reads != 2 {
		t.Errorf("reads = %d: a failed owner was read again within a minute", get.reads)
	}
	clock := time.Now().Add(2 * time.Minute)
	r.now = func() time.Time { return clock }
	get.add("Deployment", "web", "dep-1", nil, nil)
	// The ReplicaSet is still kept; only the Deployment that failed is read again.
	if chain := r.Resolve(context.Background(), pod); !chain.Resolved || get.reads != 3 {
		t.Errorf("chain = %+v, reads = %d; want the Deployment read again and the chain resolved", chain, get.reads)
	}
}

func TestResolveBareCyclicDeepAndReplacedOwners(t *testing.T) {
	r := NewOwnerResolver(&fakeMetadata{}, time.Hour)
	if chain := r.Resolve(context.Background(), podOwnedBy(nil)); !chain.Resolved || len(chain.Owners) != 0 {
		t.Errorf("bare Pod chain = %+v", chain)
	}

	cyclic := &fakeMetadata{}
	cyclic.add("A", "a", "a-1", ref("B", "b", "b-1"), nil)
	cyclic.add("B", "b", "b-1", ref("A", "a", "a-1"), nil)
	if chain := NewOwnerResolver(cyclic, time.Hour).Resolve(context.Background(), podOwnedBy(ref("A", "a", "a-1"))); chain.Resolved || len(chain.Owners) != 2 {
		t.Errorf("cyclic chain = %+v", chain)
	}

	deep := &fakeMetadata{}
	for i := 0; i < 10; i++ {
		deep.add("K", string(rune('a'+i)), string(rune('a'+i)), ref("K", string(rune('a'+i+1)), string(rune('a'+i+1))), nil)
	}
	if chain := NewOwnerResolver(deep, time.Hour).Resolve(context.Background(), podOwnedBy(ref("K", "a", "a"))); chain.Resolved || len(chain.Owners) != maxOwnerDepth {
		t.Errorf("deep chain has %d owners, resolved %v; want %d, unresolved", len(chain.Owners), chain.Resolved, maxOwnerDepth)
	}

	// The name now belongs to another object: the owner is gone.
	replaced := &fakeMetadata{}
	replaced.add("ReplicaSet", "web-5d9", "rs-2", nil, nil)
	if chain := NewOwnerResolver(replaced, time.Hour).Resolve(context.Background(), podOwnedBy(ref("ReplicaSet", "web-5d9", "rs-1"))); chain.Resolved || chain.Owners[0].UID != "rs-1" {
		t.Errorf("replaced owner chain = %+v", chain)
	}
}

func TestControllerRefPrefersTheController(t *testing.T) {
	no := false
	refs := []metav1.OwnerReference{{Name: "first", Controller: &no}, {Name: "controller", Controller: &yes}}
	if got := controllerRef(refs); got.Name != "controller" {
		t.Errorf("controllerRef = %s", got.Name)
	}
	if got := controllerRef(refs[:1]); got.Name != "first" {
		t.Errorf("without a controller = %s", got.Name)
	}
	if controllerRef(nil) != nil {
		t.Error("no owner")
	}
}

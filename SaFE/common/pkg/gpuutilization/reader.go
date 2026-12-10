/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package gpuutilization reads the GPUUtilization objects dataplane-api writes on each data-plane
// cluster, through an informer on the cluster's client factory, and writes the windows a component
// needs into the cluster's gpu-utilization-windows ConfigMap.
package gpuutilization

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdinformers "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/informers/externalversions"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
)

const (
	// StaleAfter is how long objects may go without an update before their cluster's data is
	// unavailable.
	StaleAfter = 3 * time.Minute

	resource = "gpuutilizations"
	// recheck is how long a cluster found without the GPUUtilization kind is not asked again.
	recheck = 5 * time.Minute
	// syncTimeout bounds the wait for a new informer's first list.
	syncTimeout = 10 * time.Second
)

// State says what a cluster's objects can be used for.
type State int

const (
	// Absent: the cluster has no objects, does not serve the kind, or its informer has not listed
	// yet. Its data comes from where it came from before.
	Absent State = iota
	// Fresh: the newest object was updated within StaleAfter.
	Fresh
	// Stale: the cluster has objects, but none was updated within StaleAfter; its data is
	// unavailable this round.
	Stale
)

func (s State) String() string {
	switch s {
	case Fresh:
		return "fresh"
	case Stale:
		return "stale"
	default:
		return "absent"
	}
}

// Clients are a data-plane cluster's clients: Kube writes the windows ConfigMap, AMD reads the
// objects.
type Clients struct {
	Kube kubernetes.Interface
	AMD  versioned.Interface
}

// ClientsGetter returns a cluster's clients, with a key that changes when they are rebuilt, such
// as the client factory they come from.
type ClientsGetter func(cluster string) (key any, clients Clients, err error)

// FromFactories gets each cluster's clients from its client factory: the factory's own clientset,
// and a GPUUtilization clientset on its REST config, built once per factory.
func FromFactories(factory func(cluster string) (*commonclient.ClientFactory, error)) ClientsGetter {
	var mu sync.Mutex
	type built struct {
		factory *commonclient.ClientFactory
		amd     versioned.Interface
	}
	byCluster := map[string]built{}
	return func(cluster string) (any, Clients, error) {
		f, err := factory(cluster)
		if err != nil {
			return nil, Clients{}, err
		}
		if f == nil || !f.IsValid() || f.RestConfig() == nil || f.ClientSet() == nil {
			return nil, Clients{}, fmt.Errorf("no valid client for cluster %s", cluster)
		}
		mu.Lock()
		defer mu.Unlock()
		b := byCluster[cluster]
		if b.factory != f {
			amd, err := versioned.NewForConfig(f.RestConfig())
			if err != nil {
				return nil, Clients{}, err
			}
			b = built{factory: f, amd: amd}
			byCluster[cluster] = b
		}
		return f, Clients{Kube: f.ClientSet(), AMD: b.amd}, nil
	}
}

// Reader keeps one informer per data-plane cluster on the GPUUtilization objects of
// primus-safe-dataplane, started the first time the cluster is asked about and rebuilt when its
// clients are.
type Reader struct {
	clients ClientsGetter
	now     func() time.Time

	mu       sync.Mutex
	clusters map[string]*clusterInformer
}

type clusterInformer struct {
	key     any
	clients Clients
	// missingAt is when the cluster was last found without the kind; zero when it serves it.
	missingAt time.Time
	lister    amdlisters.GPUUtilizationNamespaceLister
	synced    cache.InformerSynced
	stop      chan struct{}
}

// NewReader builds a reader on clients.
func NewReader(clients ClientsGetter) *Reader {
	return &Reader{clients: clients, now: time.Now, clusters: map[string]*clusterInformer{}}
}

// Snapshot returns the cluster's objects and what they can be used for. Only a Fresh cluster has
// a snapshot.
func (r *Reader) Snapshot(ctx context.Context, cluster string) (*Snapshot, State) {
	ci := r.informer(ctx, cluster)
	if ci == nil || ci.lister == nil {
		return nil, Absent
	}
	if !ci.synced() && !waitForSync(ctx, ci.synced) {
		klog.V(2).Infof("[gpu-utilization] the informer of cluster %s has not listed yet", cluster)
		return nil, Absent
	}
	objects, err := ci.lister.List(labels.Everything())
	if err != nil || len(objects) == 0 {
		return nil, Absent
	}
	now := r.now()
	var newest time.Time
	for _, o := range objects {
		if o.Status.ObservedAt.After(newest) {
			newest = o.Status.ObservedAt.Time
		}
	}
	if now.Sub(newest) > StaleAfter {
		return nil, Stale
	}
	return newSnapshot(objects, now), Fresh
}

// Serves reports whether the cluster serves the GPUUtilization kind, so it can be asked for
// windows.
func (r *Reader) Serves(ctx context.Context, cluster string) bool {
	ci := r.informer(ctx, cluster)
	return ci != nil && ci.lister != nil
}

// Clients returns the clients of a cluster that serves the kind.
func (r *Reader) Clients(ctx context.Context, cluster string) (Clients, bool) {
	ci := r.informer(ctx, cluster)
	if ci == nil || ci.lister == nil {
		return Clients{}, false
	}
	return ci.clients, true
}

// informer returns the cluster's informer, starting it when the cluster serves the kind; one
// whose lister is nil is a cluster that does not. nil means the cluster has no clients.
func (r *Reader) informer(ctx context.Context, cluster string) *clusterInformer {
	key, clients, err := r.clients(cluster)
	r.mu.Lock()
	defer r.mu.Unlock()
	ci := r.clusters[cluster]
	if err != nil {
		if ci != nil {
			ci.close()
			delete(r.clusters, cluster)
		}
		return nil
	}
	if ci != nil && ci.key != key {
		ci.close()
		ci = nil
	}
	if ci != nil && (ci.lister != nil || r.now().Sub(ci.missingAt) < recheck) {
		return ci
	}
	ci = &clusterInformer{key: key, clients: clients}
	r.clusters[cluster] = ci
	served, err := serves(clients.AMD)
	if err != nil || !served {
		if err != nil {
			klog.V(2).Infof("[gpu-utilization] cannot tell whether cluster %s serves %s: %v", cluster, resource, err)
		}
		ci.missingAt = r.now()
		return ci
	}
	factory := amdinformers.NewSharedInformerFactoryWithOptions(clients.AMD, 0, amdinformers.WithNamespace(v1.GPUUtilizationNamespace))
	informer := factory.Amd().V1().GPUUtilizations()
	ci.lister = informer.Lister().GPUUtilizations(v1.GPUUtilizationNamespace)
	ci.synced = informer.Informer().HasSynced
	ci.stop = make(chan struct{})
	factory.Start(ci.stop)
	klog.Infof("[gpu-utilization] watching the GPUUtilization objects of cluster %s", cluster)
	return ci
}

func (ci *clusterInformer) close() {
	if ci.stop != nil {
		close(ci.stop)
		ci.stop = nil
	}
}

// serves asks the cluster's discovery whether it serves gpuutilizations in amd.com/v1.
func serves(amd versioned.Interface) (bool, error) {
	list, err := amd.Discovery().ServerResourcesForGroupVersion(v1.SchemeGroupVersion.String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Name == resource {
			return true, nil
		}
	}
	return false, nil
}

func waitForSync(ctx context.Context, synced cache.InformerSynced) bool {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	return cache.WaitForCacheSync(ctx.Done(), synced)
}

// Close stops every informer.
func (r *Reader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, ci := range r.clusters {
		ci.close()
		delete(r.clusters, name)
	}
}

// ErrStale is the error of a cluster whose objects were not updated within StaleAfter.
var ErrStale = errors.New("the cluster's GPUUtilization objects are stale")

// ErrWindowPending is the error of a window no object of the cluster holds yet: dataplane-api
// computes a window from the round after it was written into the ConfigMap.
var ErrWindowPending = errors.New("the cluster does not compute the window yet")

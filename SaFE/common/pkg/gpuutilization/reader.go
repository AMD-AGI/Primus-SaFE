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
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	amdinformers "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/informers/externalversions"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
)

const (
	// StaleAfter is how long a cluster's newest object may go without an update before the
	// cluster's data is unavailable, and how far an object may lag the newest and still be current.
	// dataplane-api starts a round of a large cluster every 2 minutes and stamps the round's objects
	// with its start, writing them one batch after another; two rounds and a minute leave room for
	// the last objects of a round.
	StaleAfter = 5 * time.Minute
	// AbsentAfter is how long a cluster's objects may go without an update before they are taken
	// for what a data plane left when it stopped writing them, such as one whose statistics module
	// was turned off. The cluster's data then comes from where it came from before.
	AbsentAfter = time.Hour

	resource = "gpuutilizations"
	// recheck is how long a cluster found without the GPUUtilization kind is not asked again.
	recheck = 5 * time.Minute
	// discoveryTimeout bounds asking a cluster whether it serves the kind.
	discoveryTimeout = 10 * time.Second
)

// syncTimeout bounds the one wait for a new informer's first list.
var syncTimeout = 10 * time.Second

// State says what a cluster's objects can be used for.
type State int

const (
	// Absent: the cluster has no objects, does not serve the kind, its informer has not listed,
	// or its objects were not updated within AbsentAfter. Its data comes from where it came from
	// before.
	Absent State = iota
	// Fresh: the newest object was updated within StaleAfter.
	Fresh
	// Stale: the newest object was updated within AbsentAfter but not within StaleAfter; the
	// cluster's data is unavailable this round.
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
// objects, and Discovery, or AMD's without it, tells whether the cluster serves the kind.
type Clients struct {
	Kube      kubernetes.Interface
	AMD       versioned.Interface
	Discovery discovery.DiscoveryInterface
}

func (c Clients) discovery() discovery.DiscoveryInterface {
	if c.Discovery != nil {
		return c.Discovery
	}
	return c.AMD.Discovery()
}

// ClientsGetter returns a cluster's clients, with a key that changes when they are rebuilt, such
// as the client factory they come from.
type ClientsGetter func(cluster string) (key any, clients Clients, err error)

// FromFactories gets each cluster's clients from its client factory: the factory's own clientset,
// and a GPUUtilization clientset and a discovery client on its REST config, built once per
// factory. Only the discovery client has a timeout; the informer's watch must not.
func FromFactories(factory func(cluster string) (*commonclient.ClientFactory, error)) ClientsGetter {
	var mu sync.Mutex
	type built struct {
		factory   *commonclient.ClientFactory
		amd       versioned.Interface
		discovery discovery.DiscoveryInterface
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
			cfg := rest.CopyConfig(f.RestConfig())
			cfg.Timeout = discoveryTimeout
			disc, err := discovery.NewDiscoveryClientForConfig(cfg)
			if err != nil {
				return nil, Clients{}, err
			}
			b = built{factory: f, amd: amd, discovery: disc}
			byCluster[cluster] = b
		}
		return f, Clients{Kube: f.ClientSet(), AMD: b.amd, Discovery: b.discovery}, nil
	}
}

// Reader keeps one informer per data-plane cluster on the GPUUtilization objects of
// primus-safe-dataplane, started the first time the cluster is asked about and rebuilt when its
// clients are.
type Reader struct {
	clients ClientsGetter
	now     func() time.Time

	mu       sync.Mutex
	clusters map[string]*clusterSlot
}

// clusterSlot holds one cluster's informer. Its lock is held while the cluster is asked whether
// it serves the kind, so a slow cluster holds up only its own callers.
type clusterSlot struct {
	mu sync.Mutex
	ci *clusterInformer
	// removed is set when the slot left the reader; a caller that got it before then takes the
	// new one.
	removed bool
}

type clusterInformer struct {
	key     any
	clients Clients
	// missingAt is when the cluster was last found without the kind; zero when it serves it.
	missingAt time.Time
	lister    amdlisters.GPUUtilizationNamespaceLister
	synced    cache.InformerSynced
	// waited is set once a caller has waited for the first list; later callers do not wait.
	waited atomic.Bool
	stop   chan struct{}
}

// NewReader builds a reader on clients.
func NewReader(clients ClientsGetter) *Reader {
	return &Reader{clients: clients, now: time.Now, clusters: map[string]*clusterSlot{}}
}

// Snapshot returns the cluster's objects and what they can be used for. Only a Fresh cluster has
// a snapshot.
func (r *Reader) Snapshot(ctx context.Context, cluster string) (*Snapshot, State) {
	ci := r.informer(ctx, cluster)
	if ci == nil || ci.lister == nil {
		return nil, Absent
	}
	if !ci.synced() && (ci.waited.Swap(true) || !waitForSync(ctx, ci.synced)) {
		klog.V(2).Infof("[gpu-utilization] the informer of cluster %s has not listed yet", cluster)
		return nil, Absent
	}
	objects, err := ci.lister.List(labels.Everything())
	if err != nil || len(objects) == 0 {
		return nil, Absent
	}
	var newest time.Time
	for _, o := range objects {
		if o.Status.ObservedAt.After(newest) {
			newest = o.Status.ObservedAt.Time
		}
	}
	// A data plane whose clock runs ahead would otherwise stay fresh forever, and its other objects
	// would lag a newest still to come.
	now := r.now()
	if newest.After(now) {
		newest = now
	}
	switch age := now.Sub(newest); {
	case age > AbsentAfter:
		klog.V(2).Infof("[gpu-utilization] the objects of cluster %s were last updated %s ago; reading the old source", cluster, age.Round(time.Minute))
		return nil, Absent
	case age > StaleAfter:
		return nil, Stale
	}
	return newSnapshot(objects, newest), Fresh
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

// Retain stops the informers of the clusters not in clusters, such as deleted ones, which nothing
// asks about any more.
func (r *Reader) Retain(clusters []string) {
	keep := make(map[string]bool, len(clusters))
	for _, c := range clusters {
		keep[c] = true
	}
	r.mu.Lock()
	var gone []string
	for name := range r.clusters {
		if !keep[name] {
			gone = append(gone, name)
		}
	}
	r.mu.Unlock()
	r.drop(gone)
}

// Prune stops the informers of the clusters whose clients are gone, such as a deleted cluster's,
// or rebuilt since they were last asked about, for a caller with no round of cluster names to give
// Retain. A cluster asked about again gets a new informer.
func (r *Reader) Prune() {
	r.mu.Lock()
	slots := make(map[string]*clusterSlot, len(r.clusters))
	for name, slot := range r.clusters {
		slots[name] = slot
	}
	r.mu.Unlock()
	var gone []string
	for name, slot := range slots {
		key, _, err := r.clients(name)
		if err != nil {
			gone = append(gone, name)
			continue
		}
		slot.mu.Lock()
		if slot.ci != nil && slot.ci.key != key {
			slot.ci.close()
			slot.ci = nil
		}
		slot.mu.Unlock()
	}
	r.drop(gone)
}

// drop removes the slots of clusters and stops their informers.
func (r *Reader) drop(clusters []string) {
	r.mu.Lock()
	var gone []*clusterSlot
	for _, name := range clusters {
		if slot, ok := r.clusters[name]; ok {
			gone = append(gone, slot)
			delete(r.clusters, name)
		}
	}
	r.mu.Unlock()
	for _, slot := range gone {
		slot.mu.Lock()
		slot.removed = true
		if slot.ci != nil {
			slot.ci.close()
			slot.ci = nil
		}
		slot.mu.Unlock()
	}
}

// lockSlot returns the cluster's slot, locked.
func (r *Reader) lockSlot(cluster string) *clusterSlot {
	for {
		r.mu.Lock()
		slot := r.clusters[cluster]
		if slot == nil {
			slot = &clusterSlot{}
			r.clusters[cluster] = slot
		}
		r.mu.Unlock()
		slot.mu.Lock()
		if !slot.removed {
			return slot
		}
		slot.mu.Unlock()
	}
}

// informer returns the cluster's informer, starting it when the cluster serves the kind; one
// whose lister is nil is a cluster that does not. nil means the cluster has no clients. The clients
// are taken under the slot's lock, so a caller holding an older factory cannot replace the
// informer a newer one built. Discovery follows ctx: a cluster that does not answer before ctx
// ends is taken as one without the kind, so the caller has time left for another source.
func (r *Reader) informer(ctx context.Context, cluster string) *clusterInformer {
	slot := r.lockSlot(cluster)
	defer slot.mu.Unlock()
	key, clients, err := r.clients(cluster)
	ci := slot.ci
	if err != nil {
		if ci != nil {
			ci.close()
			slot.ci = nil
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
	slot.ci = ci
	served, err := servesWithin(ctx, clients.discovery())
	if errors.Is(err, context.Canceled) {
		// The caller went away; that tells nothing of the cluster, which the next caller asks again.
		slot.ci = nil
		return ci
	}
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

// servesWithin is serves within ctx: a discovery that ctx ends first is ctx's error, and its answer,
// when it comes, is dropped.
func servesWithin(ctx context.Context, d discovery.DiscoveryInterface) (bool, error) {
	type answer struct {
		served bool
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		served, err := serves(d)
		done <- answer{served, err}
	}()
	select {
	case a := <-done:
		return a.served, a.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// serves asks the cluster's discovery whether it serves gpuutilizations in amd.com/v1.
func serves(d discovery.DiscoveryInterface) (bool, error) {
	list, err := d.ServerResourcesForGroupVersion(v1.SchemeGroupVersion.String())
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
func (r *Reader) Close() { r.Retain(nil) }

// ErrStale is the error of a cluster whose objects were not updated within StaleAfter.
var ErrStale = errors.New("the cluster's GPUUtilization objects are stale")

// ErrWindowPending is the error of a window no object of the cluster holds yet: dataplane-api
// computes a window from the round after it was written into the ConfigMap.
var ErrWindowPending = errors.New("the cluster does not compute the window yet")

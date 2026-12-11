/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

const (
	// DefaultReconcileInterval is how often every Pod is written again and the
	// instances of Pods that are gone are closed.
	DefaultReconcileInterval = 5 * time.Minute
	// DefaultGPUResource is the resource a Pod's GPUs are counted from.
	DefaultGPUResource = "amd.com/gpu"
	defaultWorkers     = 4
)

// Index is the pod index Pod events keep up to date: the workload cache.
type Index interface {
	SetPod(uid, name, node string, info *cache.WorkloadInfo)
}

// Writer records Pods in the database: the Store.
type Writer interface {
	Write(ctx context.Context, d *Derived) ([]AncestorRow, error)
	Close(ctx context.Context, podUID string, end time.Time) error
	CloseMissing(ctx context.Context, live []string) (int64, error)
}

// Options configures a Watcher.
type Options struct {
	GPUResource       string
	Workers           int
	ReconcileInterval time.Duration
}

func (o Options) withDefaults() Options {
	if o.GPUResource == "" {
		o.GPUResource = DefaultGPUResource
	}
	if o.Workers <= 0 {
		o.Workers = defaultWorkers
	}
	if o.ReconcileInterval <= 0 {
		o.ReconcileInterval = DefaultReconcileInterval
	}
	return o
}

// Watcher watches the Pods that carry primus-safe.workload.id and records each
// as its events arrive, and all of them again every reconcile interval.
type Watcher struct {
	opts   Options
	owners *OwnerResolver
	store  Writer
	index  Index
	now    func() time.Time

	factory  informers.SharedInformerFactory
	informer toolscache.SharedIndexInformer
	lister   listersv1.PodLister
	queue    workqueue.TypedRateLimitingInterface[string]

	mu sync.Mutex
	// known is the uid of the Pod last recorded under each key, so a Pod that
	// is gone, or replaced by one of the same name, can be closed.
	known map[string]string

	synced   atomic.Bool
	writes   atomic.Uint64
	failures atomic.Uint64
	closed   atomic.Uint64
}

// NewInCluster returns a Watcher on the cluster it runs in.
func NewInCluster(store Writer, index Index, opts Options) (*Watcher, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config: %w", err)
	}
	return newForConfig(cfg, store, index, opts)
}

func newForConfig(cfg *rest.Config, store Writer, index Index, opts Options) (*Watcher, error) {
	// The first walk of every Pod's owners after a start reads each owner once.
	cfg.QPS, cfg.Burst = 50, 100
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("kubernetes client: %w", err)
	}
	get, err := NewMetadataGetter(cfg)
	if err != nil {
		return nil, err
	}
	return New(client, NewOwnerResolver(get, DefaultOwnerTTL), store, index, opts), nil
}

// New returns a Watcher of the Pods client lists, resolving their owners with
// owners, recording them with store and indexing them in index.
func New(client kubernetes.Interface, owners *OwnerResolver, store Writer, index Index, opts Options) *Watcher {
	w := &Watcher{
		opts:   opts.withDefaults(),
		owners: owners,
		store:  store,
		index:  index,
		now:    time.Now,
		queue:  workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		known:  map[string]string{},
	}
	w.factory = informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = WorkloadIDLabel }))
	pods := w.factory.Core().V1().Pods()
	w.informer = pods.Informer()
	w.lister = pods.Lister()
	_ = w.informer.SetTransform(stripManagedFields)
	_, _ = w.informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    w.enqueue,
		UpdateFunc: func(_, obj interface{}) { w.enqueue(obj) },
		DeleteFunc: w.enqueue,
	})
	return w
}

// stripManagedFields drops what the informer does not need from every Pod it keeps.
func stripManagedFields(obj interface{}) (interface{}, error) {
	if pod, ok := obj.(*corev1.Pod); ok {
		pod.ManagedFields = nil
	}
	return obj, nil
}

func (w *Watcher) enqueue(obj interface{}) {
	key, err := toolscache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		klog.Errorf("Pod key: %v", err)
		return
	}
	w.queue.Add(key)
}

// Run starts the informer and the workers, and reconciles every reconcile
// interval. Blocks until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	defer w.queue.ShutDown()
	w.factory.Start(ctx.Done())
	defer w.factory.Shutdown()
	if !toolscache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		return
	}
	w.synced.Store(true)
	klog.Infof("Pod informer synced: %d Pods with %s", len(w.informer.GetStore().ListKeys()), WorkloadIDLabel)

	var wg sync.WaitGroup
	for i := 0; i < w.opts.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w.processNext(ctx) {
			}
		}()
	}

	ticker := time.NewTicker(w.opts.ReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			w.queue.ShutDown()
			wg.Wait()
			return
		case <-ticker.C:
			w.reconcile(ctx)
		}
	}
}

// Synced reports whether the informer has listed the Pods.
func (w *Watcher) Synced() bool { return w.synced.Load() }

func (w *Watcher) processNext(ctx context.Context) bool {
	key, quit := w.queue.Get()
	if quit {
		return false
	}
	defer w.queue.Done(key)
	if err := w.sync(ctx, key); err != nil {
		w.failures.Add(1)
		klog.V(1).Infof("Recording Pod %s, retrying: %v", key, err)
		w.queue.AddRateLimited(key)
		return true
	}
	w.queue.Forget(key)
	return true
}

// reconcile queues every Pod the informer holds and every Pod recorded since
// that it no longer holds, so a missed event is made up for, and closes the
// open instances of SaFE Pods that no longer exist.
func (w *Watcher) reconcile(ctx context.Context) {
	pods, err := w.lister.List(labels.Everything())
	if err != nil {
		klog.Errorf("Pod reconcile: list: %v", err)
		return
	}
	live := make([]string, 0, len(pods))
	keys := map[string]bool{}
	for _, pod := range pods {
		live = append(live, string(pod.UID))
		key, err := toolscache.MetaNamespaceKeyFunc(pod)
		if err == nil {
			keys[key] = true
		}
	}
	w.mu.Lock()
	for key := range w.known {
		keys[key] = true
	}
	w.mu.Unlock()
	for key := range keys {
		w.queue.Add(key)
	}
	n, err := w.store.CloseMissing(ctx, live)
	if err != nil {
		klog.Errorf("Pod reconcile: close the instances of Pods that are gone: %v", err)
	} else if n > 0 {
		w.closed.Add(uint64(n))
		klog.Infof("Pod reconcile: closed %d instances of Pods that are gone", n)
	}
	w.owners.Prune()
	klog.V(2).Infof("Pod reconcile: %d Pods queued", len(keys))
}

// sync records the Pod under key as the informer holds it, or closes it when
// the informer no longer does. The index is updated even when the database
// write fails, from what the Pod alone tells.
func (w *Watcher) sync(ctx context.Context, key string) error {
	namespace, name, err := toolscache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil
	}
	pod, err := w.lister.Pods(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		return w.forget(ctx, key, "")
	}
	if err != nil {
		return err
	}
	if err := w.forget(ctx, key, string(pod.UID)); err != nil {
		return err
	}
	return w.record(ctx, key, pod)
}

// forget closes the Pod last recorded under key unless it is keep.
func (w *Watcher) forget(ctx context.Context, key, keep string) error {
	w.mu.Lock()
	uid := w.known[key]
	w.mu.Unlock()
	if uid == "" || uid == keep {
		return nil
	}
	w.index.SetPod(uid, "", "", nil)
	if err := w.store.Close(ctx, uid, w.now()); err != nil {
		return fmt.Errorf("close the instance of Pod %s: %w", uid, err)
	}
	w.mu.Lock()
	if w.known[key] == uid {
		delete(w.known, key)
	}
	w.mu.Unlock()
	return nil
}

func (w *Watcher) record(ctx context.Context, key string, pod *corev1.Pod) error {
	chain := w.owners.Resolve(ctx, pod)
	d := Derive(pod, chain, w.opts.GPUResource, w.now())
	safeChain, err := w.store.Write(ctx, &d)
	if err == nil {
		w.writes.Add(1)
	}
	var info *cache.WorkloadInfo
	if d.Instance.Live() {
		info = d.Info(safeChain)
	}
	w.index.SetPod(d.Instance.UID, d.Instance.Name, d.Instance.Node, info)
	w.mu.Lock()
	w.known[key] = d.Instance.UID
	w.mu.Unlock()
	return err
}

// WriteMetrics writes the watcher's metrics in the Prometheus text format.
func (w *Watcher) WriteMetrics(out io.Writer) {
	synced := 0
	if w.Synced() {
		synced = 1
	}
	fmt.Fprintf(out, "# HELP telemetry_gateway_pod_informer_synced Whether the Pod informer has listed the Pods.\n")
	fmt.Fprintf(out, "# TYPE telemetry_gateway_pod_informer_synced gauge\n")
	fmt.Fprintf(out, "telemetry_gateway_pod_informer_synced %d\n", synced)
	fmt.Fprintf(out, "# HELP telemetry_gateway_pod_writes_total Pods recorded in the database.\n")
	fmt.Fprintf(out, "# TYPE telemetry_gateway_pod_writes_total counter\n")
	fmt.Fprintf(out, "telemetry_gateway_pod_writes_total %d\n", w.writes.Load())
	fmt.Fprintf(out, "# HELP telemetry_gateway_pod_write_failures_total Pods whose recording failed and was retried.\n")
	fmt.Fprintf(out, "# TYPE telemetry_gateway_pod_write_failures_total counter\n")
	fmt.Fprintf(out, "telemetry_gateway_pod_write_failures_total %d\n", w.failures.Load())
	fmt.Fprintf(out, "# HELP telemetry_gateway_pod_instances_closed_total Instances closed by the reconcile because their Pod was gone.\n")
	fmt.Fprintf(out, "# TYPE telemetry_gateway_pod_instances_closed_total counter\n")
	fmt.Fprintf(out, "telemetry_gateway_pod_instances_closed_total %d\n", w.closed.Load())
	fmt.Fprintf(out, "# HELP telemetry_gateway_pod_owner_read_failures_total Owner reads that failed, leaving a Pod's owner chain unresolved.\n")
	fmt.Fprintf(out, "# TYPE telemetry_gateway_pod_owner_read_failures_total counter\n")
	fmt.Fprintf(out, "telemetry_gateway_pod_owner_read_failures_total %d\n", w.owners.Failures())
}

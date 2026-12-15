/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package alerting sends the alerts of the data planes. It watches the Alert objects dataplane-api writes on each
// data-plane cluster, holds back the silenced and the inhibited ones, and submits one notification per alert,
// state and destination to SaFE's notification framework, which sends it and records the outcome. A notification
// is identified by the alert's firing, its state and its destination, and the framework stores each once, so an
// alert seen again, after a restart, a new leader or a cluster reconnecting, is not sent again.
package alerting

import (
	"context"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/informers/externalversions"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

// Config configures the dispatcher.
type Config struct {
	// SyncInterval is how often the clusters are listed to watch the new ones and stop the gone ones.
	SyncInterval time.Duration
	// Resync goes over every alert again this often, so an alert whose silence ended is sent.
	Resync  time.Duration
	Workers int
	// Inhibit holds back the alerts about a GPU, an RDMA device or a workload on a node while a critical alert about
	// the node itself fires.
	Inhibit bool
	// WorkloadRecipients sends a workload's alerts by e-mail to its owner and the managers of its workspace.
	WorkloadRecipients bool
}

// DefaultConfig lists the clusters every 30 seconds and goes over the alerts every minute.
func DefaultConfig() Config {
	return Config{SyncInterval: 30 * time.Second, Resync: time.Minute, Workers: 2, Inhibit: true, WorkloadRecipients: true}
}

// store is the notification table.
type store interface {
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
	NotificationExists(ctx context.Context, topic, uid string) (bool, error)
}

// clusterClients returns a key of a cluster's client, which changes when the client is replaced, as when the
// cluster's credentials are refreshed, and how to build the client of its Alert objects.
type clusterClients func(cluster string) (key any, build func() (versioned.Interface, error), err error)

type alertKey struct{ cluster, name string }

type watcher struct {
	key    any
	lister amdlisters.AlertNamespaceLister
	synced cache.InformerSynced
	stop   chan struct{}
}

// Dispatcher sends the alerts of every data-plane cluster.
type Dispatcher struct {
	client  client.Client
	db      store
	clients clusterClients
	cfg     Config
	queue   workqueue.TypedRateLimitingInterface[alertKey]
	now     func() time.Time

	mu       sync.Mutex
	watchers map[string]*watcher
	// submitted are the uids submitted by this process, so an alert seen again does not query the table.
	submitted sync.Map
}

// NewDispatcher builds a dispatcher; c reads the management cluster's objects.
func NewDispatcher(c client.Client, db store, clients clusterClients, cfg Config) *Dispatcher {
	return &Dispatcher{
		client:  c,
		db:      db,
		clients: clients,
		cfg:     cfg,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[alertKey](),
			workqueue.TypedRateLimitingQueueConfig[alertKey]{Name: "alert-dispatch"}),
		now:      time.Now,
		watchers: map[string]*watcher{},
	}
}

// Run watches the clusters and sends their alerts until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range d.cfg.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d.processNext(ctx) {
			}
		}()
	}
	ticker := time.NewTicker(d.cfg.SyncInterval)
	defer ticker.Stop()
	for {
		d.syncWatchers(ctx)
		select {
		case <-ctx.Done():
			d.queue.ShutDown()
			wg.Wait()
			d.stopAll()
			return
		case <-ticker.C:
		}
	}
}

// syncWatchers watches the Alert objects of every cluster with a client, and stops watching the others.
func (d *Dispatcher) syncWatchers(ctx context.Context) {
	clusters := &v1.ClusterList{}
	if err := d.client.List(ctx, clusters); err != nil {
		klog.Errorf("[alert-dispatch] list clusters: %v", err)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := map[string]bool{}
	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		if !cluster.DeletionTimestamp.IsZero() {
			continue
		}
		key, build, err := d.clients(cluster.Name)
		if err != nil {
			klog.V(4).Infof("[alert-dispatch] no client for cluster %s yet: %v", cluster.Name, err)
			continue
		}
		seen[cluster.Name] = true
		w := d.watchers[cluster.Name]
		if w != nil && w.key == key {
			continue
		}
		amd, err := build()
		if err != nil {
			klog.Warningf("[alert-dispatch] client of cluster %s: %v", cluster.Name, err)
			continue
		}
		if w != nil {
			close(w.stop)
		}
		d.watchers[cluster.Name] = d.watch(cluster.Name, key, amd)
	}
	for name, w := range d.watchers {
		if !seen[name] {
			close(w.stop)
			delete(d.watchers, name)
		}
	}
}

func (d *Dispatcher) watch(cluster string, key any, amd versioned.Interface) *watcher {
	factory := externalversions.NewSharedInformerFactoryWithOptions(amd, d.cfg.Resync, externalversions.WithNamespace(v1.AlertNamespace))
	informer := factory.Amd().V1().Alerts()
	enqueue := func(obj any) {
		if a, ok := obj.(*v1.Alert); ok {
			d.queue.Add(alertKey{cluster: cluster, name: a.Name})
		}
	}
	_, _ = informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    enqueue,
		UpdateFunc: func(_, obj any) { enqueue(obj) },
	})
	w := &watcher{key: key, lister: informer.Lister().Alerts(v1.AlertNamespace), synced: informer.Informer().HasSynced,
		stop: make(chan struct{})}
	factory.Start(w.stop)
	klog.Infof("[alert-dispatch] watching the alerts of cluster %s", cluster)
	return w
}

func (d *Dispatcher) stopAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.watchers {
		close(w.stop)
		delete(d.watchers, name)
	}
}

func (d *Dispatcher) watcherOf(cluster string) *watcher {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.watchers[cluster]
}

// maxRetries is how often an alert that could not be sent is tried again before the next resync is left to it.
const maxRetries = 5

func (d *Dispatcher) processNext(ctx context.Context) bool {
	key, quit := d.queue.Get()
	if quit {
		return false
	}
	defer d.queue.Done(key)
	if err := d.process(ctx, key); err != nil {
		if d.queue.NumRequeues(key) < maxRetries {
			d.queue.AddRateLimited(key)
			return true
		}
		klog.Warningf("[alert-dispatch] alert %s of cluster %s: %v; the next resync tries again", key.name, key.cluster, err)
	}
	d.queue.Forget(key)
	return true
}

func (d *Dispatcher) process(ctx context.Context, key alertKey) error {
	w := d.watcherOf(key.cluster)
	if w == nil {
		return nil
	}
	alert, err := w.lister.Get(key.name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return d.dispatch(ctx, key.cluster, alert, w.lister)
}

// dispatch submits the notifications of an alert in its state, unless it is silenced or inhibited. A resolved alert
// is sent only to the destinations its firing was sent to.
func (d *Dispatcher) dispatch(ctx context.Context, cluster string, alert *v1.Alert, others amdlisters.AlertNamespaceLister) error {
	st := alert.Status
	if st.State != v1.AlertStateFiring && st.State != v1.AlertStateResolved {
		return nil
	}
	now := d.now()
	matchLabels := alertLabels(cluster, alert)
	silenced, err := d.silenced(ctx, matchLabels, now)
	if err != nil || silenced {
		return err
	}
	if st.State == v1.AlertStateFiring && d.cfg.Inhibit && inhibited(alert, others) {
		return nil
	}
	var rule *v1.AlertRule
	if st.Rule != "" {
		rule = &v1.AlertRule{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: st.Rule}, rule); apierrors.IsNotFound(err) {
			rule = nil
		} else if err != nil {
			return err
		}
	}
	targets, err := d.targets(ctx, alert, rule)
	if err != nil {
		return err
	}
	alertID := AlertID(cluster, alert.Name)
	data := templateData(cluster, alert, rule, now)
	for _, t := range targets {
		uid := deliveryUID(alertID, st.StartsAt.Time, st.State, t.destination)
		if _, done := d.submitted.Load(uid); done {
			continue
		}
		if st.State == v1.AlertStateResolved {
			fired, err := d.db.NotificationExists(ctx, topicAlert, deliveryUID(alertID, st.StartsAt.Time, v1.AlertStateFiring, t.destination))
			if err != nil {
				return err
			}
			if !fired {
				continue
			}
		}
		if err := d.submit(ctx, uid, alertID, st.State, t, data, now); err != nil {
			return fmt.Errorf("submit the notification to %s: %w", t.destination, err)
		}
		d.submitted.Store(uid, struct{}{})
	}
	return nil
}

// alertLabels are what silences match: the alert's labels with its name, severity and cluster.
func alertLabels(cluster string, alert *v1.Alert) labels.Set {
	out := labels.Set{}
	for k, v := range alert.Status.Labels {
		out[k] = v
	}
	out["alertname"], out["severity"] = alert.Status.Rule, alert.Status.Severity
	if out["cluster"] == "" {
		out["cluster"] = cluster
	}
	return out
}

// inhibited reports whether an alert about a GPU, an RDMA device or a workload on a node is held back by a critical
// alert about the node itself, firing on the same cluster.
func inhibited(alert *v1.Alert, others amdlisters.AlertNamespaceLister) bool {
	switch alert.Status.Labels["entity_scope"] {
	case "gpu", "rdma", "workload":
	default:
		return false
	}
	node := nodeOf(alert)
	if node == "" {
		return false
	}
	all, err := others.List(labels.Everything())
	if err != nil {
		return false
	}
	for _, o := range all {
		st := o.Status
		if o.Name != alert.Name && st.State == v1.AlertStateFiring && st.Severity == string(v1.AlertSeverityCritical) &&
			st.Labels["entity_scope"] == "node" && nodeOf(o) == node {
			return true
		}
	}
	return false
}

func nodeOf(alert *v1.Alert) string {
	if n := alert.Status.Subject.Node; n != "" {
		return n
	}
	return alert.Status.Labels["node"]
}

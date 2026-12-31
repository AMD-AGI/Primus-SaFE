/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"sync"
	"time"

	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/informers/externalversions"
	amdlisters "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/listers/amd/v1"
)

type watcher struct {
	key    any
	lister amdlisters.AlertNamespaceLister
	synced cache.InformerSynced
	stop   chan struct{}
}

// alertWatchers keeps an informer on the Alert objects of every data-plane cluster.
type alertWatchers struct {
	client  client.Client
	clients clusterClients
	resync  time.Duration
	// changed is called for each alert added, changed or seen at a resync, and deleted for one whose object is gone.
	changed, deleted func(alertKey)

	mu       sync.Mutex
	watchers map[string]*watcher
}

func newAlertWatchers(c client.Client, clients clusterClients, resync time.Duration) *alertWatchers {
	return &alertWatchers{client: c, clients: clients, resync: resync, changed: func(alertKey) {}, deleted: func(alertKey) {},
		watchers: map[string]*watcher{}}
}

// syncWatchers watches the Alert objects of every cluster with a client, and stops watching the others.
func (d *alertWatchers) syncWatchers(ctx context.Context) {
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

// watch starts an informer on a cluster's Alert objects, which queues each alert as it is added or changed and forgets
// what was submitted for one that is deleted.
func (d *alertWatchers) watch(cluster string, key any, amd versioned.Interface) *watcher {
	factory := externalversions.NewSharedInformerFactoryWithOptions(amd, d.resync, externalversions.WithNamespace(v1.AlertNamespace))
	informer := factory.Amd().V1().Alerts()
	enqueue := func(obj any) {
		if a, ok := obj.(*v1.Alert); ok {
			d.changed(alertKey{cluster: cluster, name: a.Name})
		}
	}
	_, _ = informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    enqueue,
		UpdateFunc: func(_, obj any) { enqueue(obj) },
		DeleteFunc: func(obj any) {
			if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tomb.Obj
			}
			if a, ok := obj.(*v1.Alert); ok {
				d.deleted(alertKey{cluster: cluster, name: a.Name})
			}
		},
	})
	w := &watcher{key: key, lister: informer.Lister().Alerts(v1.AlertNamespace), synced: informer.Informer().HasSynced,
		stop: make(chan struct{})}
	factory.Start(w.stop)
	klog.Infof("[alert-dispatch] watching the alerts of cluster %s", cluster)
	return w
}

// stopAll stops every informer.
func (d *alertWatchers) stopAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, w := range d.watchers {
		close(w.stop)
		delete(d.watchers, name)
	}
}

// watcherOf is the informer of a cluster, nil when it is not watched.
func (d *alertWatchers) watcherOf(cluster string) *watcher {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.watchers[cluster]
}

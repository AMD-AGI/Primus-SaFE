/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// Module is the statistics module of one dataplane-api replica.
type Module struct {
	cfg     Config
	store   *store
	vm      *vmclient.Client
	kube    kubernetes.Interface
	amd     versioned.Interface
	metrics *metrics
	timing  electionTiming
	now     func() time.Time
}

// New builds the module; db must be writable. Its metrics go to reg.
func New(cfg Config, db *sql.DB, vm *vmclient.Client, kube kubernetes.Interface, amd versioned.Interface,
	reg prometheus.Registerer) (*Module, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Module{
		cfg:     cfg,
		store:   &store{db: db},
		vm:      vm,
		kube:    kube,
		amd:     amd,
		metrics: newMetrics(reg),
		timing:  defaultElectionTiming,
		now:     time.Now,
	}, nil
}

// Run campaigns for the Lease until ctx ends and runs the jobs while this replica holds it.
func (m *Module) Run(ctx context.Context) {
	runElected(ctx, m.kube, m.cfg.Namespace, m.cfg.LeaseName, m.cfg.Identity, m.timing,
		func(leading bool) {
			if leading {
				m.metrics.leader.Set(1)
			} else {
				m.metrics.leader.Set(0)
			}
		}, m.runJobs)
}

// runJobs runs every job until ctx ends.
func (m *Module) runJobs(ctx context.Context) {
	jobs := []func(context.Context){
		(&overviewJob{cfg: m.cfg, store: m.store, nodes: m.listNodes, metrics: m.metrics}).run,
		(&cacheJob{cfg: m.cfg, store: m.store, vm: m.vm, metrics: m.metrics}).run,
		(&hourlyJob{cfg: m.cfg, store: m.store, vm: m.vm, workspaces: m.workspaceNodes, metrics: m.metrics, now: m.now}).run,
		(&workloadStatsJob{cfg: m.cfg, store: m.store, vm: m.vm, metrics: m.metrics}).run,
		(&objectsJob{cfg: m.cfg, source: m.store, vm: m.vm, kube: m.kube, amd: m.amd, metrics: m.metrics, now: m.now}).run,
	}
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job(ctx)
		}()
	}
	wg.Wait()
}

func (m *Module) listNodes(ctx context.Context) ([]corev1.Node, error) {
	list, err := m.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// workspaceNodes maps each workspace to the nodes carrying its label.
func (m *Module) workspaceNodes(ctx context.Context) (map[string][]string, error) {
	nodes, err := m.listNodes(ctx)
	if err != nil {
		return nil, err
	}
	return groupByLabel(nodes, m.cfg.WorkspaceNodeLabel), nil
}

func groupByLabel(nodes []corev1.Node, label string) map[string][]string {
	out := map[string][]string{}
	for i := range nodes {
		if ws := nodes[i].Labels[label]; ws != "" {
			out[ws] = append(out[ws], nodes[i].Name)
		}
	}
	return out
}

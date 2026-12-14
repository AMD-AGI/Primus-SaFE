/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
)

const (
	statsSyncInterval = 60 * time.Second
	// workloadStatisticType marks the rows the statistics sync writes.
	workloadStatisticType = "gpu_utilization"
)

var (
	statsSyncSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_stats_sync_skipped_total",
		Help: "Rounds of the statistics sync that kept a cluster's last values, by why: absent (no GPUUtilization objects) or stale.",
	}, []string{"cluster", "state"})
	statsSyncErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "safe_stats_sync_errors_total",
		Help: "Failed operations of the statistics sync, by stage.",
	}, []string{"stage"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(statsSyncSkipped, statsSyncErrors)
}

// statsStore is the part of the management database the statistics sync writes.
type statsStore interface {
	GetWorkloadStatisticsByWorkloadIDs(ctx context.Context, workloadIDs []string) (map[string]*model.WorkloadStatistic, error)
	CreateWorkloadStatistic(ctx context.Context, stat *model.WorkloadStatistic) error
	UpdateWorkloadStatistic(ctx context.Context, stat *model.WorkloadStatistic) error
	UpsertNodeStatistic(ctx context.Context, stat *model.NodeStatistic) error
}

// snapshotSource returns a cluster's GPUUtilization objects, and forgets the clusters that are gone.
type snapshotSource interface {
	Snapshot(ctx context.Context, cluster string) (*gpuutilization.Snapshot, gpuutilization.State)
	Retain(clusters []string)
}

// StatsSyncer writes, every 60 seconds, the GPU utilization of each cluster's running SaFE
// workloads into workload_statistic and of its nodes into node_statistic, from the cluster's
// GPUUtilization objects. A cluster without fresh objects keeps its last values.
type StatsSyncer struct {
	client.Client
	snapshots snapshotSource
	connect   func() statsStore
	store     statsStore
	interval  time.Duration
	now       func() time.Time
}

// SetupStatsSyncer registers the statistics sync. It is skipped when the database is not enabled,
// that is when connect is nil; connect returns the store, or nil while the database cannot be
// reached.
func SetupStatsSyncer(mgr manager.Manager, reader *gpuutilization.Reader, connect func() statsStore) error {
	if connect == nil || reader == nil {
		klog.Info("[stats-syncer] database not enabled, skipping")
		return nil
	}
	if err := mgr.Add(&StatsSyncer{
		Client: mgr.GetClient(), snapshots: reader, connect: connect, interval: statsSyncInterval, now: time.Now,
	}); err != nil {
		return err
	}
	klog.Info("[stats-syncer] registered")
	return nil
}

// NeedLeaderElection makes the sync run only on the elected leader.
func (s *StatsSyncer) NeedLeaderElection() bool { return true }

// Start waits for the database, then syncs every interval.
func (s *StatsSyncer) Start(ctx context.Context) error {
	delay := usageStoreRetryMin
	for s.store == nil {
		if s.store = s.connect(); s.store != nil {
			break
		}
		klog.Warningf("[stats-syncer] database not reachable, retrying in %s", delay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(2*delay, usageStoreRetryMax)
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		s.syncOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// syncOnce syncs every cluster, and stops the reader's informers of deleted ones; the reader is
// shared with the usage collector, which asks only about existing clusters too.
func (s *StatsSyncer) syncOnce(ctx context.Context) {
	clusters := &v1.ClusterList{}
	if err := s.List(ctx, clusters); err != nil {
		statsSyncErrors.WithLabelValues("list").Inc()
		klog.ErrorS(err, "[stats-syncer] failed to list clusters")
		return
	}
	names := make([]string, 0, len(clusters.Items))
	for i := range clusters.Items {
		names = append(names, clusters.Items[i].Name)
		s.syncCluster(ctx, clusters.Items[i].Name)
	}
	s.snapshots.Retain(names)
}

func (s *StatsSyncer) syncCluster(ctx context.Context, cluster string) {
	snapshot, state := s.snapshots.Snapshot(ctx, cluster)
	if state != gpuutilization.Fresh {
		statsSyncSkipped.WithLabelValues(cluster, state.String()).Inc()
		return
	}
	s.syncWorkloads(ctx, cluster, snapshot.Workloads())
	s.syncNodes(ctx, cluster, snapshot.Nodes())
}

// syncWorkloads writes one row per running SaFE workload, by its id: the 3-hour average, and the
// peak and the samples of the 3-hour window when the cluster computes it.
func (s *StatsSyncer) syncWorkloads(ctx context.Context, cluster string, objects []*v1.GPUUtilization) {
	byID := map[string]*v1.GPUUtilization{}
	for _, o := range objects {
		if o.Status.Subject.ID != "" && o.Status.Avg3h != nil {
			byID[o.Status.Subject.ID] = o
		}
	}
	if len(byID) == 0 {
		return
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	existing, err := s.store.GetWorkloadStatisticsByWorkloadIDs(ctx, ids)
	if err != nil {
		statsSyncErrors.WithLabelValues("workload").Inc()
		klog.ErrorS(err, "[stats-syncer] failed to read workload statistics", "cluster", cluster)
		return
	}
	now := s.now().UTC()
	for id, o := range byID {
		stat := existing[id]
		create := stat == nil
		if create {
			stat = &model.WorkloadStatistic{WorkloadID: id, CreatedAt: now}
		}
		stat.WorkloadUID = o.Status.Subject.SafeUID
		stat.Cluster = cluster
		stat.Workspace = o.Status.Subject.Namespace
		stat.StatisticType = workloadStatisticType
		stat.AvgGpuUsage3H = *o.Status.Avg3h
		stat.MaxGpuUsage3H, stat.DataPointsCount = 0, 0
		if w := o.Window(3 * time.Hour); w != nil {
			stat.MaxGpuUsage3H, stat.DataPointsCount = w.Max, int32(w.Samples)
		}
		stat.UpdatedAt = now
		if create {
			err = s.store.CreateWorkloadStatistic(ctx, stat)
		} else {
			err = s.store.UpdateWorkloadStatistic(ctx, stat)
		}
		if err != nil {
			statsSyncErrors.WithLabelValues("workload").Inc()
			klog.ErrorS(err, "[stats-syncer] failed to write a workload statistic", "cluster", cluster, "workload", id)
		}
	}
}

// syncNodes writes each node's 3-hour average under the name of its SaFE node, which the node
// list looks it up by; a node without samples, such as one without GPUs, keeps its last value.
func (s *StatsSyncer) syncNodes(ctx context.Context, cluster string, objects []*v1.GPUUtilization) {
	if len(objects) == 0 {
		return
	}
	nodes := &v1.NodeList{}
	if err := s.List(ctx, nodes, client.MatchingLabels{v1.ClusterIdLabel: cluster}); err != nil {
		statsSyncErrors.WithLabelValues("node").Inc()
		klog.ErrorS(err, "[stats-syncer] failed to list nodes", "cluster", cluster)
		return
	}
	adminName := map[string]string{}
	for i := range nodes.Items {
		if k8sName := nodes.Items[i].GetK8sNodeName(); k8sName != "" {
			adminName[k8sName] = nodes.Items[i].Name
		}
	}
	now := s.now().UTC()
	for _, o := range objects {
		if o.Status.Avg3h == nil || o.Status.Subject.Name == "" {
			continue
		}
		name := o.Status.Subject.Name
		if a, ok := adminName[name]; ok {
			name = a
		}
		if err := s.store.UpsertNodeStatistic(ctx, &model.NodeStatistic{
			Cluster: cluster, NodeName: name, GpuUtilization: *o.Status.Avg3h, UpdatedAt: now,
		}); err != nil {
			statsSyncErrors.WithLabelValues("node").Inc()
			klog.ErrorS(err, "[stats-syncer] failed to write a node statistic", "cluster", cluster, "node", name)
		}
	}
}

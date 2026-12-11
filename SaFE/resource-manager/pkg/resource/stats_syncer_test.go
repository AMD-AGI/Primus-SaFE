/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
)

type fakeStatsStore struct {
	workloads map[string]*model.WorkloadStatistic
	nodes     map[string]*model.NodeStatistic
	nextID    int32
	updates   int
}

func newFakeStatsStore() *fakeStatsStore {
	return &fakeStatsStore{workloads: map[string]*model.WorkloadStatistic{}, nodes: map[string]*model.NodeStatistic{}}
}

func (s *fakeStatsStore) GetWorkloadStatisticsByWorkloadIDs(_ context.Context, ids []string) (map[string]*model.WorkloadStatistic, error) {
	out := map[string]*model.WorkloadStatistic{}
	for _, id := range ids {
		if w, ok := s.workloads[id]; ok {
			c := *w
			out[id] = &c
		}
	}
	return out, nil
}

func (s *fakeStatsStore) CreateWorkloadStatistic(_ context.Context, stat *model.WorkloadStatistic) error {
	s.nextID++
	stat.ID = s.nextID
	c := *stat
	s.workloads[stat.WorkloadID] = &c
	return nil
}

func (s *fakeStatsStore) UpdateWorkloadStatistic(_ context.Context, stat *model.WorkloadStatistic) error {
	if s.workloads[stat.WorkloadID] == nil || s.workloads[stat.WorkloadID].ID != stat.ID {
		return errors.New("update of a row that does not exist")
	}
	s.updates++
	c := *stat
	s.workloads[stat.WorkloadID] = &c
	return nil
}

func (s *fakeStatsStore) UpsertNodeStatistic(_ context.Context, stat *model.NodeStatistic) error {
	c := *stat
	s.nodes[stat.Cluster+"/"+stat.NodeName] = &c
	return nil
}

func statsNode(name string, avg3h *float64, observed time.Time) *v1.GPUUtilization {
	return &v1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationNodeName(name), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{Subject: v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectNode, Name: name},
			ObservedAt: metav1.NewTime(observed), Step: "1m", Avg3h: avg3h},
	}
}

func TestStatsSyncerWritesFreshClustersAndKeepsTheOthers(t *testing.T) {
	observed := time.Now()
	clusters := map[string]gpuutilization.Clients{
		"c-fresh": gpuCluster(
			gpuWorkload("u1", "train-1", ptrFloat(41.2), observed, v1.GPUUtilizationWindow{Window: "3h", Max: 63, Avg: 41.2, Samples: 170, ExpectedSamples: 180}),
			gpuWorkload("u2", "", ptrFloat(10), observed),
			gpuWorkload("u3", "quiet-1", nil, observed),
			statsNode("n1", ptrFloat(30), observed), statsNode("n2", ptrFloat(20), observed), statsNode("cpu-0", nil, observed),
		),
		"c-stale":  gpuCluster(gpuWorkload("u9", "old-1", ptrFloat(99), observed.Add(-10*time.Minute))),
		"c-absent": gpuCluster(),
	}
	scheme, err := genMockScheme()
	require.NoError(t, err)
	n1 := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "admin-n1", Labels: map[string]string{v1.ClusterIdLabel: "c-fresh"}}}
	n1.Status.MachineStatus.HostName = "n1"
	objs := []client.Object{n1}
	for name := range clusters {
		objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	objs = append(objs, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c-no-client"}})
	store := newFakeStatsStore()
	store.workloads["old-1"] = &model.WorkloadStatistic{ID: 100, WorkloadID: "old-1", Cluster: "c-stale", AvgGpuUsage3H: 12}
	store.nodes["c-stale/admin-n9"] = &model.NodeStatistic{Cluster: "c-stale", NodeName: "admin-n9", GpuUtilization: 5}
	snapshots := &retainRecorder{snapshotSource: testReader(t, clusters)}
	s := &StatsSyncer{
		Client:    ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		snapshots: snapshots, store: store, interval: time.Minute, now: time.Now,
	}
	staleBefore := testutil.ToFloat64(statsSyncSkipped.WithLabelValues("c-stale", "stale"))
	absentBefore := testutil.ToFloat64(statsSyncSkipped.WithLabelValues("c-absent", "absent"))

	s.syncOnce(context.Background())

	train := store.workloads["train-1"]
	require.NotNil(t, train)
	assert.Equal(t, model.WorkloadStatistic{
		ID: train.ID, WorkloadID: "train-1", WorkloadUID: "u1", Cluster: "c-fresh", Workspace: "team-a", StatisticType: "gpu_utilization",
		AvgGpuUsage3H: 41.2, MaxGpuUsage3H: 63, DataPointsCount: 170, CreatedAt: train.CreatedAt, UpdatedAt: train.UpdatedAt,
	}, *train)
	assert.Len(t, store.workloads, 2, "a workload SaFE did not submit, or without samples, is not written")
	assert.Equal(t, 12.0, store.workloads["old-1"].AvgGpuUsage3H, "a stale cluster keeps its last values")
	assert.Equal(t, 30.0, store.nodes["c-fresh/admin-n1"].GpuUtilization, "a node is written under its SaFE node's name")
	assert.Equal(t, 20.0, store.nodes["c-fresh/n2"].GpuUtilization, "a node without a SaFE node keeps its own name")
	assert.Nil(t, store.nodes["c-fresh/cpu-0"], "a node without samples is not written")
	assert.Equal(t, 5.0, store.nodes["c-stale/admin-n9"].GpuUtilization)
	assert.Equal(t, staleBefore+1, testutil.ToFloat64(statsSyncSkipped.WithLabelValues("c-stale", "stale")))
	assert.Equal(t, absentBefore+1, testutil.ToFloat64(statsSyncSkipped.WithLabelValues("c-absent", "absent")))
	assert.ElementsMatch(t, []string{"c-fresh", "c-stale", "c-absent", "c-no-client"}, snapshots.retained,
		"the reader keeps the informers of existing clusters only")

	// The next round updates the same row.
	s.syncOnce(context.Background())
	assert.Equal(t, 1, store.updates)
	assert.Equal(t, train.ID, store.workloads["train-1"].ID)
}

// retainRecorder records the clusters the syncer retains.
type retainRecorder struct {
	snapshotSource
	retained []string
}

func (r *retainRecorder) Retain(clusters []string) {
	r.retained = clusters
	r.snapshotSource.Retain(clusters)
}

func TestSetupStatsSyncerWithoutADatabase(t *testing.T) {
	assert.NoError(t, SetupStatsSyncer(nil, nil, nil))
}

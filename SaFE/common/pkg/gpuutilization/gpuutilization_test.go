/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpuutilization

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

var now = time.Date(2026, 12, 9, 8, 0, 30, 0, time.UTC)

func workload(uid string, observed time.Time, windows ...v1.GPUUtilizationWindow) *v1.GPUUtilization {
	return &v1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationWorkloadName(uid), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{
			Subject:    v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectWorkload, SafeUID: uid},
			ObservedAt: metav1.NewTime(observed), Step: "1m", Windows: windows,
		},
	}
}

func node(name string, observed time.Time) *v1.GPUUtilization {
	return &v1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationNodeName(name), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{Subject: v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectNode, Name: name},
			ObservedAt: metav1.NewTime(observed), Step: "1m"},
	}
}

var window30m = v1.GPUUtilizationWindow{Window: "30m", Max: 4, Avg: 2.5, Samples: 29, ExpectedSamples: 30,
	Nodes: []v1.GPUUtilizationNode{{Node: "n1", Max: 4, Samples: 29}}}

// amdClients is a cluster that serves GPUUtilization, or not, holding objects.
func amdClients(serves bool, objects ...runtime.Object) *amdfake.Clientset {
	amd := amdfake.NewSimpleClientset(objects...) //nolint:staticcheck
	if serves {
		amd.Resources = []*metav1.APIResourceList{{GroupVersion: "amd.com/v1", APIResources: []metav1.APIResource{
			{Name: "gpuutilizations", Namespaced: true, Kind: "GPUUtilization"},
		}}}
	}
	return amd
}

// fakeClusters hands out each cluster's clients; a missing one has no client.
type fakeClusters map[string]Clients

func (f fakeClusters) get(cluster string) (any, Clients, error) {
	c, ok := f[cluster]
	if !ok {
		return nil, Clients{}, errors.New("no client")
	}
	return c.AMD, c, nil
}

func newTestReader(t *testing.T, clusters fakeClusters) *Reader {
	t.Helper()
	r := NewReader(clusters.get)
	r.now = func() time.Time { return now }
	t.Cleanup(r.Close)
	return r
}

type fallback struct{ calls []string }

func (f *fallback) GetWorkloadGPUWindow(_ context.Context, cluster string, uids []string, window, _ string) ([]robustclient.WorkloadGPUWindow, error) {
	f.calls = append(f.calls, cluster)
	return []robustclient.WorkloadGPUWindow{{UID: uids[0], Overall: robustclient.GPUWindowOverall{Max: 99}}}, nil
}

func TestTheSourceIsChosenPerCluster(t *testing.T) {
	clusters := fakeClusters{
		"no-kind":    {AMD: amdClients(false), Kube: kubefake.NewClientset()},
		"no-objects": {AMD: amdClients(true), Kube: kubefake.NewClientset()},
		"fresh": {AMD: amdClients(true, workload("w1", now.Add(-time.Minute), window30m), workload("ended", now.Add(-time.Minute), window30m),
			workload("gone", now.Add(-10*time.Minute), window30m), node("n1", now.Add(-time.Minute))), Kube: kubefake.NewClientset()},
		"stale": {AMD: amdClients(true, workload("w1", now.Add(-6*time.Minute), window30m)), Kube: kubefake.NewClientset()},
	}
	ended := clusters["fresh"].AMD.(*amdfake.Clientset)
	obj, _ := ended.Tracker().Get(v1.SchemeGroupVersion.WithResource("gpuutilizations"), v1.GPUUtilizationNamespace, "workload-ended")
	o := obj.(*v1.GPUUtilization)
	o.Status.EndedAt = &metav1.Time{Time: now.Add(-5 * time.Minute)}
	require.NoError(t, ended.Tracker().Update(v1.SchemeGroupVersion.WithResource("gpuutilizations"), o, v1.GPUUtilizationNamespace))

	fb := &fallback{}
	src := &WindowSource{Reader: newTestReader(t, clusters), Fallback: fb}
	ctx := context.Background()

	for _, cluster := range []string{"no-client", "no-kind", "no-objects"} {
		got, err := src.GetWorkloadGPUWindow(ctx, cluster, []string{"w1"}, "30m", "1m")
		require.NoError(t, err, cluster)
		assert.Equal(t, 99.0, got[0].Overall.Max, "%s reads the old source", cluster)
	}
	assert.Equal(t, []string{"no-client", "no-kind", "no-objects"}, fb.calls)

	got, err := src.GetWorkloadGPUWindow(ctx, "fresh", []string{"w1", "ended", "gone", "unknown"}, "30m", "1m")
	require.NoError(t, err)
	assert.Equal(t, []robustclient.WorkloadGPUWindow{{
		UID:     "w1",
		Overall: robustclient.GPUWindowOverall{Max: 4, Avg: 2.5, Samples: 29, ExpectedSamples: 30},
		Nodes:   []robustclient.GPUWindowNode{{Node: "n1", Max: 4, Samples: 29}},
	}}, got, "only current objects of running workloads answer")
	assert.True(t, got[0].Covered())

	_, err = src.GetWorkloadGPUWindow(ctx, "stale", []string{"w1"}, "30m", "1m")
	assert.ErrorIs(t, err, ErrStale)
	assert.Equal(t, "stale", SkipReason(err))

	_, err = src.GetWorkloadGPUWindow(ctx, "fresh", []string{"w1"}, "2h", "1m")
	assert.ErrorIs(t, err, ErrWindowPending, "a window no object holds yet")
	assert.Equal(t, "window_pending", SkipReason(err))

	got, err = src.GetWorkloadGPUWindow(ctx, "fresh", []string{"w1"}, "30m", "30s")
	require.NoError(t, err)
	assert.Empty(t, got, "an object read at another step does not answer")
	assert.Len(t, fb.calls, 3, "neither a fresh nor a stale cluster reads the old source")
}

func TestStalenessGoesByTheNewestObject(t *testing.T) {
	newest := now.Add(-290 * time.Second)
	clusters := fakeClusters{"c": {AMD: amdClients(true,
		workload("ended-long-ago", now.Add(-50*time.Minute), window30m),
		workload("tail-of-the-round", newest.Add(-4*time.Minute), window30m),
		node("n1", newest)), Kube: kubefake.NewClientset()}}
	r := newTestReader(t, clusters)
	snapshot, state := r.Snapshot(context.Background(), "c")
	require.Equal(t, Fresh, state, "one object updated within 5 minutes keeps the cluster fresh")
	assert.Len(t, snapshot.Workloads(), 1, "an object 4 minutes behind the newest is current; one 45 minutes behind is not")
	assert.Equal(t, v1.GPUUtilizationWorkloadName("tail-of-the-round"), snapshot.Workloads()[0].Name)
	assert.Len(t, snapshot.Nodes(), 1)

	r.now = func() time.Time { return now.Add(11 * time.Second) }
	_, state = r.Snapshot(context.Background(), "c")
	assert.Equal(t, Stale, state)

	r.now = func() time.Time { return newest.Add(AbsentAfter + time.Second) }
	_, state = r.Snapshot(context.Background(), "c")
	assert.Equal(t, Absent, state, "objects not updated for an hour are left behind; the old source answers")
}

func TestTheInformerIsRebuiltWithTheClients(t *testing.T) {
	clusters := fakeClusters{"c": {AMD: amdClients(true, workload("w1", now, window30m)), Kube: kubefake.NewClientset()}}
	r := newTestReader(t, clusters)
	snapshot, _ := r.Snapshot(context.Background(), "c")
	require.Len(t, snapshot.Workloads(), 1)

	clusters["c"] = Clients{AMD: amdClients(true, workload("w2", now, window30m), workload("w3", now, window30m)), Kube: kubefake.NewClientset()}
	snapshot, state := r.Snapshot(context.Background(), "c")
	require.Equal(t, Fresh, state)
	assert.Len(t, snapshot.Workloads(), 2, "a rebuilt client factory gets a new informer")

	delete(clusters, "c")
	_, state = r.Snapshot(context.Background(), "c")
	assert.Equal(t, Absent, state)
}

func TestWindowsAreWrittenUnderTheWritersKey(t *testing.T) {
	kube := kubefake.NewClientset()
	clusters := fakeClusters{
		"c":       {AMD: amdClients(true), Kube: kube},
		"no-kind": {AMD: amdClients(false), Kube: kubefake.NewClientset()},
	}
	r := newTestReader(t, clusters)
	ctx := context.Background()
	// resource-manager wrote its key first.
	_, err := kube.CoreV1().ConfigMaps(v1.GPUUtilizationNamespace).Apply(ctx,
		corev1apply.ConfigMap(v1.GPUUtilizationWindowsConfigMap, v1.GPUUtilizationNamespace).WithData(map[string]string{"resource-manager": "5m"}),
		metav1.ApplyOptions{FieldManager: "safe-resource-manager"})
	require.NoError(t, err)

	w := NewWindowsWriter(r, "job-manager")
	clock := now
	w.now = func() time.Time { return clock }
	require.NoError(t, w.Write(ctx, "c", []string{"2h", "30m", "120m", "1h30m"}))
	cm, err := kube.CoreV1().ConfigMaps(v1.GPUUtilizationNamespace).Get(ctx, v1.GPUUtilizationWindowsConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"resource-manager": "5m", "job-manager": "30m,90m,2h"}, cm.Data)

	writes := func() int {
		n := 0
		for _, a := range kube.Actions() {
			if a.GetVerb() == "patch" {
				n++
			}
		}
		return n
	}
	before := writes()
	require.NoError(t, w.Write(ctx, "c", []string{"30m", "2h", "90m"}))
	assert.Equal(t, before, writes(), "an unchanged value is not written again")
	clock = clock.Add(11 * time.Minute)
	require.NoError(t, w.Write(ctx, "c", []string{"30m", "2h", "90m"}))
	assert.Equal(t, before+1, writes(), "an unchanged value is written again after 10 minutes")

	require.NoError(t, w.Write(ctx, "c", nil))
	cm, _ = kube.CoreV1().ConfigMaps(v1.GPUUtilizationNamespace).Get(ctx, v1.GPUUtilizationWindowsConfigMap, metav1.GetOptions{})
	assert.Equal(t, map[string]string{"resource-manager": "5m", "job-manager": ""}, cm.Data, "no windows clears only this key")

	require.NoError(t, w.Write(ctx, "no-kind", []string{"30m"}))
	require.NoError(t, w.Write(ctx, "no-client", []string{"30m"}))
	assert.Empty(t, clusters["no-kind"].Kube.(*kubefake.Clientset).Actions(), "a cluster without GPUUtilization is left alone")

	assert.Error(t, w.Write(ctx, "c", []string{"soon"}))
}

func TestFormatWindows(t *testing.T) {
	got, err := FormatWindows([]string{" 2h", "5m", "300s", "1h30m"})
	require.NoError(t, err)
	assert.Equal(t, "5m,90m,2h", got)
	got, err = FormatWindows(nil)
	require.NoError(t, err)
	assert.Empty(t, got)
	_, err = FormatWindows([]string{"-1m"})
	assert.Error(t, err)
}

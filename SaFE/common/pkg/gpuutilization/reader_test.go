/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package gpuutilization

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/discovery"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

// blockingDiscovery answers discovery only once released, as an unreachable apiserver does not.
type blockingDiscovery struct {
	discovery.DiscoveryInterface
	release chan struct{}
}

func (d blockingDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	<-d.release
	return d.DiscoveryInterface.ServerResourcesForGroupVersion(gv)
}

func TestASlowClusterHoldsUpOnlyItsOwnCallers(t *testing.T) {
	release := make(chan struct{})
	slow := amdClients(true)
	clusters := fakeClusters{
		"slow": {AMD: slow, Kube: kubefake.NewClientset(), Discovery: blockingDiscovery{slow.Discovery(), release}},
		"fast": {AMD: amdClients(true, workload("w1", now, window30m)), Kube: kubefake.NewClientset()},
	}
	r := newTestReader(t, clusters)
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		r.Snapshot(context.Background(), "slow")
	}()
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, state := r.Snapshot(ctx, "fast")
	assert.Equal(t, Fresh, state)
	assert.Less(t, time.Since(start), 900*time.Millisecond, "another cluster's discovery held this one up")

	close(release)
	select {
	case <-slowDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow cluster did not finish once released")
	}
}

// TestTheLatestClientsWin calls a cluster from many goroutines while its clients change on every
// call: the informer left is the one on the last clients handed out.
func TestTheLatestClientsWin(t *testing.T) {
	amd := amdClients(true)
	var issued atomic.Int64
	r := NewReader(func(string) (any, Clients, error) {
		return issued.Add(1), Clients{AMD: amd, Kube: kubefake.NewClientset()}, nil
	})
	t.Cleanup(r.Close)
	done := make(chan struct{})
	for i := 0; i < 20; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			r.Serves(context.Background(), "c")
		}()
	}
	for i := 0; i < 20; i++ {
		<-done
	}
	r.mu.Lock()
	slot := r.clusters["c"]
	r.mu.Unlock()
	slot.mu.Lock()
	defer slot.mu.Unlock()
	assert.Equal(t, issued.Load(), slot.ci.key, "an earlier caller's clients replaced a later one's")
}

func TestADataPlaneClockAheadDoesNotHideTheOtherObjects(t *testing.T) {
	clusters := fakeClusters{"c": {AMD: amdClients(true,
		workload("ahead", now.Add(30*time.Minute), window30m),
		workload("w1", now.Add(-time.Minute), window30m)), Kube: kubefake.NewClientset()}}
	snapshot, state := newTestReader(t, clusters).Snapshot(context.Background(), "c")
	require.Equal(t, Fresh, state)
	assert.Len(t, snapshot.Workloads(), 2, "objects are judged against now when the newest is ahead of it")
}

// ctxFallback answers from the fallback and records whether its context was still live.
type ctxFallback struct{ live bool }

func (f *ctxFallback) GetWorkloadGPUWindow(ctx context.Context, _ string, uids []string, _, _ string) ([]robustclient.WorkloadGPUWindow, error) {
	f.live = ctx.Err() == nil
	return []robustclient.WorkloadGPUWindow{{UID: uids[0], Overall: robustclient.GPUWindowOverall{Avg: 17}}}, nil
}

// A cluster whose discovery does not answer takes at most half the caller's time, so the fallback
// is asked with time left; a caller that went away leaves the cluster to be asked again.
func TestDiscoveryFollowsTheCallerAndLeavesTheFallbackTime(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := amdClients(true)
	clusters := fakeClusters{"slow": {AMD: slow, Kube: kubefake.NewClientset(), Discovery: blockingDiscovery{slow.Discovery(), release}}}
	r := newTestReader(t, clusters)
	fb := &ctxFallback{}
	source := &WindowSource{Reader: r, Fallback: fb}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	windows, err := source.GetWorkloadGPUWindow(ctx, "slow", []string{"u1"}, "5m", "1m")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	assert.Less(t, time.Since(start), 900*time.Millisecond)
	assert.True(t, fb.live, "the fallback was asked with time left")

	r.mu.Lock()
	ci := r.clusters["slow"].ci
	r.mu.Unlock()
	require.NotNil(t, ci)
	assert.False(t, ci.missingAt.IsZero(), "a discovery that timed out is a cluster without the kind until the recheck")

	gone := fakeClusters{"slow": clusters["slow"]}
	r2 := newTestReader(t, gone)
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, state := r2.Snapshot(cancelled, "slow")
	assert.Equal(t, Absent, state)
	r2.mu.Lock()
	assert.Nil(t, r2.clusters["slow"].ci, "a caller that went away tells nothing of the cluster")
	r2.mu.Unlock()
}

// Prune stops the informer of a cluster whose clients are gone, and of one whose clients were
// rebuilt, without the cluster being asked about; a cluster asked about again gets a new informer.
func TestPruneStopsTheInformersOfGoneAndRebuiltClusters(t *testing.T) {
	clusters := fakeClusters{
		"kept":    {AMD: amdClients(true, workload("w1", now, window30m)), Kube: kubefake.NewClientset()},
		"gone":    {AMD: amdClients(true, workload("w2", now, window30m)), Kube: kubefake.NewClientset()},
		"rebuilt": {AMD: amdClients(true, workload("w3", now, window30m)), Kube: kubefake.NewClientset()},
	}
	r := newTestReader(t, clusters)
	ctx := context.Background()
	for name := range clusters {
		_, state := r.Snapshot(ctx, name)
		require.Equal(t, Fresh, state, name)
	}
	r.mu.Lock()
	kept, gone, rebuilt := r.clusters["kept"], r.clusters["gone"], r.clusters["rebuilt"]
	keptInformer, oldInformer := kept.ci, rebuilt.ci
	r.mu.Unlock()

	delete(clusters, "gone")
	clusters["rebuilt"] = Clients{AMD: amdClients(true, workload("w3", now, window30m)), Kube: kubefake.NewClientset()}
	r.Prune()

	r.mu.Lock()
	_, stillGone := r.clusters["gone"]
	r.mu.Unlock()
	assert.False(t, stillGone)
	assert.True(t, gone.removed)
	assert.Nil(t, gone.ci, "the informer of a deleted cluster was not stopped")
	assert.Nil(t, rebuilt.ci, "the informer on the old clients was not stopped")
	assert.Nil(t, oldInformer.stop)
	assert.Same(t, keptInformer, kept.ci, "a cluster with the same clients keeps its informer")

	_, state := r.Snapshot(ctx, "rebuilt")
	assert.Equal(t, Fresh, state, "a cluster asked about again gets a new informer")
}

func TestRetainStopsTheInformersOfOtherClusters(t *testing.T) {
	clusters := fakeClusters{
		"a": {AMD: amdClients(true, workload("w1", now, window30m)), Kube: kubefake.NewClientset()},
		"b": {AMD: amdClients(true, workload("w2", now, window30m)), Kube: kubefake.NewClientset()},
	}
	r := newTestReader(t, clusters)
	ctx := context.Background()
	_, _ = r.Snapshot(ctx, "a")
	_, _ = r.Snapshot(ctx, "b")
	r.mu.Lock()
	gone := r.clusters["b"]
	r.mu.Unlock()
	require.NotNil(t, gone)

	r.Retain([]string{"a"})
	r.mu.Lock()
	_, kept := r.clusters["a"]
	_, still := r.clusters["b"]
	r.mu.Unlock()
	assert.True(t, kept)
	assert.False(t, still, "a deleted cluster keeps its informer")
	assert.True(t, gone.removed)
	assert.Nil(t, gone.ci, "the informer of a deleted cluster was not stopped")

	_, state := r.Snapshot(ctx, "b")
	assert.Equal(t, Fresh, state, "a cluster asked about again gets a new informer")
}

func TestAnInformerThatNeverListsIsWaitedForOnce(t *testing.T) {
	saved := syncTimeout
	syncTimeout = 200 * time.Millisecond
	t.Cleanup(func() { syncTimeout = saved })

	amd := amdClients(true)
	amd.PrependReactor("list", "gpuutilizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("gpuutilizations is forbidden")
	})
	r := newTestReader(t, fakeClusters{"c": {AMD: amd, Kube: kubefake.NewClientset()}})
	start := time.Now()
	_, state := r.Snapshot(context.Background(), "c")
	assert.Equal(t, Absent, state)
	assert.GreaterOrEqual(t, time.Since(start), syncTimeout, "the first caller waits for the first list")

	start = time.Now()
	_, state = r.Snapshot(context.Background(), "c")
	assert.Equal(t, Absent, state)
	assert.Less(t, time.Since(start), syncTimeout/2, "later callers do not wait again")
}

func TestADiscoveryErrorIsAClusterWithoutTheKind(t *testing.T) {
	amd := amdClients(true)
	r := newTestReader(t, fakeClusters{"c": {AMD: amd, Kube: kubefake.NewClientset(), Discovery: erroringDiscovery{amd.Discovery()}}})
	assert.False(t, r.Serves(context.Background(), "c"))
	_, ok := r.Clients(context.Background(), "c")
	assert.False(t, ok)
}

type erroringDiscovery struct{ discovery.DiscoveryInterface }

func (erroringDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, errors.New("connection refused")
}

// apiserver answers discovery of amd.com/v1 with gpuutilizations and counts the requests.
func apiserver(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var discoveries atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/apis/amd.com/v1" {
			discoveries.Add(1)
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"amd.com/v1",
				"resources":[{"name":"gpuutilizations","namespaced":true,"kind":"GPUUtilization","verbs":["list","watch"]}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &discoveries
}

func TestFromFactoriesBuildsTheClientsOncePerFactory(t *testing.T) {
	srv, discoveries := apiserver(t)
	newFactory := func(host string) *commonclient.ClientFactory {
		f := commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c", kubefake.NewClientset())
		f.AttachRestConfigForTest(&rest.Config{Host: host})
		return f
	}
	current := newFactory(srv.URL)
	var factoryErr error
	get := FromFactories(func(string) (*commonclient.ClientFactory, error) { return current, factoryErr })

	key, c1, err := get("c")
	require.NoError(t, err)
	assert.Same(t, current, key)
	require.NotNil(t, c1.Discovery)
	_, c2, _ := get("c")
	assert.Same(t, c1.AMD, c2.AMD, "the same factory reuses its clients")

	r := NewReader(get)
	t.Cleanup(r.Close)
	assert.True(t, r.Serves(context.Background(), "c"), "discovery goes to the cluster's apiserver")
	assert.Equal(t, int64(1), discoveries.Load())

	current = newFactory(srv.URL)
	_, c3, _ := get("c")
	assert.NotSame(t, c1.AMD, c3.AMD, "a rebuilt factory gets new clients")

	current = newFactory("http://[::1")
	_, _, err = get("c")
	assert.Error(t, err, "a REST config that does not build")

	invalid := newFactory(srv.URL)
	invalid.SetValid(false, "certificate expired")
	current = invalid
	_, _, err = get("c")
	assert.ErrorContains(t, err, "no valid client")

	current, factoryErr = nil, errors.New("no such cluster")
	_, _, err = get("c")
	assert.ErrorContains(t, err, "no such cluster")
}

func TestClientsFallBackToTheirClientsetsDiscovery(t *testing.T) {
	amd := amdfake.NewSimpleClientset() //nolint:staticcheck
	assert.Same(t, amd.Discovery(), Clients{AMD: amd}.discovery())
}

func TestWindowsPastTheEighthOfAllWritersAreReported(t *testing.T) {
	kube := kubefake.NewClientset()
	r := newTestReader(t, fakeClusters{"c": {AMD: amdClients(true), Kube: kube}})
	ctx := context.Background()
	_, err := kube.CoreV1().ConfigMaps(v1.GPUUtilizationNamespace).Apply(ctx,
		corev1apply.ConfigMap(v1.GPUUtilizationWindowsConfigMap, v1.GPUUtilizationNamespace).WithData(map[string]string{"resource-manager": "5m"}),
		metav1.ApplyOptions{FieldManager: "safe-resource-manager"})
	require.NoError(t, err)

	w := NewWindowsWriter(r, "job-manager")
	require.NoError(t, w.Write(ctx, "c", []string{"10m", "20m", "30m", "40m", "50m", "1h", "2h", "3h"}))
	assert.Equal(t, 1.0, testutil.ToFloat64(windowsDropped.WithLabelValues("c", dropPastEighth)), "5m and eight more: the longest is dropped")

	// The data plane rejects a part-minute window before it counts the eight.
	require.NoError(t, w.Write(ctx, "c", []string{"330s", "10m", "15m", "20m", "30m", "1h", "2h", "4h"}))
	assert.Equal(t, 1.0, testutil.ToFloat64(windowsDropped.WithLabelValues("c", dropPartMinute)))
	assert.Equal(t, 0.0, testutil.ToFloat64(windowsDropped.WithLabelValues("c", dropPastEighth)), "5m and seven whole-minute windows fit")

	require.NoError(t, w.Write(ctx, "c", []string{"5m", "3h"}))
	assert.Equal(t, 0.0, testutil.ToFloat64(windowsDropped.WithLabelValues("c", dropPastEighth)))
	assert.Equal(t, 0.0, testutil.ToFloat64(windowsDropped.WithLabelValues("c", dropPartMinute)))

	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	found := false
	for _, f := range families {
		found = found || f.GetName() == "safe_gpu_utilization_windows_dropped"
	}
	assert.True(t, found, "the gauge is served with controller-runtime's registry, the one /metrics exposes")
}

func TestStatesReasonsAndBadArguments(t *testing.T) {
	assert.Equal(t, []string{"absent", "fresh", "stale"}, []string{Absent.String(), Fresh.String(), Stale.String()})
	assert.Equal(t, "error", SkipReason(errors.New("timeout")))

	src := &WindowSource{Reader: newTestReader(t, fakeClusters{
		"c": {AMD: amdClients(true, workload("w1", now, window30m)), Kube: kubefake.NewClientset()},
	})}
	_, err := src.GetWorkloadGPUWindow(context.Background(), "none", []string{"w1"}, "30m", "1m")
	assert.ErrorContains(t, err, "no other source")
	_, err = src.GetWorkloadGPUWindow(context.Background(), "c", []string{"w1"}, "half an hour", "1m")
	assert.ErrorContains(t, err, "is not a duration")
	_, err = src.GetWorkloadGPUWindow(context.Background(), "c", []string{"w1"}, "30m", "0s")
	assert.ErrorContains(t, err, "is not a duration")
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// The ranking's GPU utilization comes from a cluster's GPUUtilization objects while they are fresh, so a cluster
// whose robust-api address is gone keeps it; from robust-api while the cluster has none; and is left out while its
// objects are stale or the cluster has neither.
func TestUsageGPUUtilizationFromTheDataPlane(t *testing.T) {
	object := gpuObject

	serving := func(objects ...runtime.Object) *amdfake.Clientset {
		amd := amdfake.NewSimpleClientset(objects...) //nolint:staticcheck
		amd.Resources = []*metav1.APIResourceList{{GroupVersion: "amd.com/v1", APIResources: []metav1.APIResource{
			{Name: "gpuutilizations", Namespaced: true, Kind: v1.GPUUtilizationKind},
		}}}
		return amd
	}
	clusters := map[string]gpuutilization.Clients{
		"fresh":   {AMD: serving(object("u1", time.Now(), 42)), Kube: kubefake.NewClientset()},
		"stale":   {AMD: serving(object("u1", time.Now().Add(-10*time.Minute), 42)), Kube: kubefake.NewClientset()},
		"robust":  {AMD: amdfake.NewSimpleClientset(), Kube: kubefake.NewClientset()}, //nolint:staticcheck
		"neither": {AMD: amdfake.NewSimpleClientset(), Kube: kubefake.NewClientset()}, //nolint:staticcheck
	}
	getter := func(cluster string) (any, gpuutilization.Clients, error) {
		c, ok := clusters[cluster]
		if !ok {
			return nil, gpuutilization.Clients{}, errors.New("no client")
		}
		return c.AMD, c, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req robustclient.GPUWindowRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		assert.Equal(t, "5m", req.Window)
		_ = json.NewEncoder(w).Encode(robustclient.GPUWindowResponse{Workloads: []robustclient.WorkloadGPUWindow{{
			UID: "u1", Overall: robustclient.GPUWindowOverall{Avg: 17, Max: 20, Samples: 5, ExpectedSamples: 5}}}})
	}))
	defer srv.Close()
	rc := robustclient.NewClient(robustclient.ClientConfig{})
	rc.RegisterCluster("robust", srv.URL)
	h := &Handler{gpuWindows: newGPUWindowSource(getter, rc)}
	ctx := context.Background()

	assert.Equal(t, map[string]float64{"u1": 42}, h.gpuUtilization(ctx, "fresh", []string{"u1"}, 5*time.Minute))
	assert.Equal(t, map[string]float64{"u1": 17}, h.gpuUtilization(ctx, "robust", []string{"u1"}, 5*time.Minute))
	assert.Empty(t, h.gpuUtilization(ctx, "stale", []string{"u1"}, 5*time.Minute))
	assert.Empty(t, h.gpuUtilization(ctx, "neither", []string{"u1"}, 5*time.Minute))
	assert.Empty(t, h.gpuUtilization(ctx, "unknown", []string{"u1"}, 5*time.Minute))
}

// A cluster's GPUUtilization clients come from the client factory the client manager keeps for it; a cluster without
// one has none.
func TestGPUClusterClientsFromTheClientManager(t *testing.T) {
	factory := k8sclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", kubefake.NewClientset())
	factory.AttachRestConfigForTest(&rest.Config{Host: "http://127.0.0.1:1"})
	om := commonutils.NewObjectManager()
	om.AddOrReplace("c1", factory)
	get := gpuClusterClients(om)

	key, clients, err := get("c1")
	require.NoError(t, err)
	assert.Same(t, factory, key)
	assert.NotNil(t, clients.AMD)
	assert.NotNil(t, clients.Kube)
	_, _, err = get("c2")
	assert.Error(t, err)
}

// gpuObject is the GPUUtilization object of workload uid, observed at observed, with a 5m window of avg.
func gpuObject(uid string, observed time.Time, avg float64) *v1.GPUUtilization {
	return &v1.GPUUtilization{
		TypeMeta:   metav1.TypeMeta{Kind: v1.GPUUtilizationKind, APIVersion: "amd.com/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationWorkloadName(uid), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{
			Subject:    v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectWorkload, SafeUID: uid},
			ObservedAt: metav1.NewTime(observed), Step: "1m",
			Windows: []v1.GPUUtilizationWindow{{Window: "5m", Avg: avg, Max: avg, Samples: 5, ExpectedSamples: 5}},
		},
	}
}

// robustAPI answers every GPU window request with u1 at an average of 17.
func robustAPI(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(robustclient.GPUWindowResponse{Workloads: []robustclient.WorkloadGPUWindow{{
			UID: "u1", Overall: robustclient.GPUWindowOverall{Avg: 17, Max: 20, Samples: 5, ExpectedSamples: 5}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// gpuAPIServer serves the discovery, list and watch of the GPUUtilization objects, as a cluster's apiserver does.
func gpuAPIServer(t *testing.T, objects ...*v1.GPUUtilization) *httptest.Server {
	t.Helper()
	list := v1.GPUUtilizationList{TypeMeta: metav1.TypeMeta{Kind: "GPUUtilizationList", APIVersion: "amd.com/v1"},
		ListMeta: metav1.ListMeta{ResourceVersion: "1"}}
	for _, o := range objects {
		list.Items = append(list.Items, *o)
	}
	body, err := json.Marshal(list)
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/apis/amd.com/v1":
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"amd.com/v1",
				"resources":[{"name":"gpuutilizations","namespaced":true,"kind":"GPUUtilization","verbs":["list","watch"]}]}`))
		case strings.HasSuffix(r.URL.Path, "/gpuutilizations") && r.URL.Query().Get("watch") == "true":
			// A watch that lists: the objects as ADDED, then the bookmark that ends the initial events.
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			if r.URL.Query().Get("sendInitialEvents") == "true" {
				for i := range list.Items {
					_ = enc.Encode(map[string]any{"type": "ADDED", "object": list.Items[i]})
				}
				_ = enc.Encode(map[string]any{"type": "BOOKMARK", "object": map[string]any{"kind": v1.GPUUtilizationKind,
					"apiVersion": "amd.com/v1", "metadata": map[string]any{"resourceVersion": "1",
						"annotations": map[string]string{"k8s.io/initial-events-end": "true"}}}})
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case strings.HasSuffix(r.URL.Path, "/gpuutilizations"):
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// recordingManager records the runnables it is given, and fails to add them with err.
type recordingManager struct {
	runnables []manager.Runnable
	err       error
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.runnables = append(m.runnables, r)
	return m.err
}

// The handler's source reads the objects of a cluster in the client manager the apiserver shares, through its
// factory's REST config, and robust-api through rc for a cluster without them; the manager gets a pruner that runs
// on every replica and stops the informers with the manager.
func TestHandlerGPUWindowsReadTheClientManagersClustersAndRobust(t *testing.T) {
	srv := gpuAPIServer(t, gpuObject("u1", time.Now(), 42))
	factory := k8sclient.NewClientFactoryWithOnlyClient(context.Background(), "c-objects", kubefake.NewClientset())
	factory.AttachRestConfigForTest(&rest.Config{Host: srv.URL})
	om := commonutils.NewObjectManagerSingleton()
	om.AddOrReplace("c-objects", factory)
	t.Cleanup(func() { _ = om.Delete("c-objects") })
	rc := robustclient.NewClient(robustclient.ClientConfig{})
	rc.RegisterCluster("c-robust", robustAPI(t).URL)

	mgr := &recordingManager{}
	source, err := gpuWindowsOf(mgr, rc)
	require.NoError(t, err)
	require.Len(t, mgr.runnables, 1)
	pruner, ok := mgr.runnables[0].(gpuReaderPruner)
	require.True(t, ok)
	assert.False(t, pruner.NeedLeaderElection())
	assert.Equal(t, gpuPruneInterval, pruner.every)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		assert.NoError(t, pruner.Start(ctx))
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	h := &Handler{gpuWindows: source}
	assert.Equal(t, map[string]float64{"u1": 42}, h.gpuUtilization(context.Background(), "c-objects", []string{"u1"}, 5*time.Minute))
	assert.Equal(t, map[string]float64{"u1": 17}, h.gpuUtilization(context.Background(), "c-robust", []string{"u1"}, 5*time.Minute))

	_, err = gpuWindowsOf(&recordingManager{err: errors.New("the manager has started")}, rc)
	assert.Error(t, err)
}

// The pruner asks the reader about its clusters' clients on its own, so the informer of a cluster that left the
// client manager is stopped although nothing reads it again.
func TestGPUReaderPrunerPrunesWithoutReads(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	clients := gpuutilization.Clients{AMD: amdfake.NewSimpleClientset(), Kube: kubefake.NewClientset()} //nolint:staticcheck
	source := newGPUWindowSource(func(string) (any, gpuutilization.Clients, error) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		return clients.AMD, clients, nil
	}, nil)
	_, _ = source.GetWorkloadGPUWindow(context.Background(), "c1", []string{"u1"}, "5m", "1m")
	mu.Lock()
	before := asked
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		_ = gpuReaderPruner{reader: source.Reader, every: 10 * time.Millisecond}.Start(ctx)
		close(stopped)
	}()
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return asked > before
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-stopped
}

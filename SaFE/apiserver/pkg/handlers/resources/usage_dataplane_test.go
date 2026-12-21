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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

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
	object := func(uid string, observed time.Time, avg float64) *v1.GPUUtilization {
		return &v1.GPUUtilization{
			ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationWorkloadName(uid), Namespace: v1.GPUUtilizationNamespace},
			Status: v1.GPUUtilizationStatus{
				Subject:    v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectWorkload, SafeUID: uid},
				ObservedAt: metav1.NewTime(observed), Step: "1m",
				Windows: []v1.GPUUtilizationWindow{{Window: "5m", Avg: avg, Max: avg, Samples: 5, ExpectedSamples: 5}},
			},
		}
	}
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

func ptrFloat(v float64) *float64 { return &v }

func gpuWorkload(uid, id string, avg3h *float64, observed time.Time, windows ...v1.GPUUtilizationWindow) *v1.GPUUtilization {
	return &v1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationWorkloadName(uid), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{
			Subject:    v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectWorkload, SafeUID: uid, ID: id, Namespace: "team-a"},
			ObservedAt: metav1.NewTime(observed), Step: "1m", Avg3h: avg3h, Windows: windows,
		},
	}
}

// gpuCluster serves the GPUUtilization kind with the given objects.
func gpuCluster(objects ...*v1.GPUUtilization) gpuutilization.Clients {
	amd := amdfake.NewSimpleClientset() //nolint:staticcheck
	amd.Resources = []*metav1.APIResourceList{{GroupVersion: "amd.com/v1", APIResources: []metav1.APIResource{{Name: "gpuutilizations", Namespaced: true}}}}
	for _, o := range objects {
		_ = amd.Tracker().Add(o)
	}
	return gpuutilization.Clients{AMD: amd, Kube: kubefake.NewClientset()}
}

func testReader(t *testing.T, clusters map[string]gpuutilization.Clients) *gpuutilization.Reader {
	t.Helper()
	r := gpuutilization.NewReader(func(cluster string) (any, gpuutilization.Clients, error) {
		c, ok := clusters[cluster]
		if !ok {
			return nil, gpuutilization.Clients{}, errors.New("no client")
		}
		return c.AMD, c, nil
	})
	t.Cleanup(r.Close)
	return r
}

// recordedUsageWindows keeps what was written, by cluster.
type recordedUsageWindows struct {
	mu        sync.Mutex
	byCluster map[string][]string
}

func (r *recordedUsageWindows) Write(_ context.Context, cluster string, windows []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byCluster[cluster] = windows
	return nil
}

func TestUsageCollectorWritesItsWindowAndReadsTheObjectsOfAClusterThatHasThem(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 7, 30, 0, time.UTC)
	c, store, robust := newTestUsageCollector(t, now,
		usageTestWorkspace("ws1", "c1"), usageTestWorkspace("ws2", "c2"),
		usageTestWorkload("a", "ws1"), usageTestWorkload("b", "ws2"))
	reader := testReader(t, map[string]gpuutilization.Clients{"c1": gpuCluster(
		gpuWorkload("a-uid", "a", nil, time.Now(), v1.GPUUtilizationWindow{Window: "5m", Max: 80, Avg: 70, Samples: 5, ExpectedSamples: 5}),
	)})
	c.source = &gpuutilization.WindowSource{Reader: reader, Fallback: robust}
	written := &recordedUsageWindows{byCluster: map[string][]string{}}
	c.windows = written
	robust.byCluster["c2"] = []robustclient.WorkloadGPUWindow{
		{UID: "b-uid", Overall: robustclient.GPUWindowOverall{Avg: 20, Samples: 5, ExpectedSamples: 5}},
	}

	require.NoError(t, c.sample(context.Background(), now.Truncate(c.interval)))

	assert.Equal(t, map[string][]string{"c1": {"5m"}, "c2": {"5m"}}, written.byCluster, "each cluster is asked for the sample window")
	gpu1 := usageRowOf(store.samples, "ws1", common.AmdGpu)
	require.NotNil(t, gpu1)
	require.NotNil(t, gpu1.Busy)
	assert.InDelta(t, 5.6, *gpu1.Busy, 1e-9, "70 percent of 8 GPUs, from the object")
	gpu2 := usageRowOf(store.samples, "ws2", common.AmdGpu)
	require.NotNil(t, gpu2)
	require.NotNil(t, gpu2.Busy)
	assert.InDelta(t, 1.6, *gpu2.Busy, 1e-9, "20 percent of 8 GPUs, from Robust")
	assert.Equal(t, []string{"5m"}, robust.windows, "only the cluster without objects asks Robust")
}

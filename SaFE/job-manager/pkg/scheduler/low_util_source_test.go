/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdfake "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/fake"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

func TestLowUtilSkipsAClusterWhoseObjectsAreStale(t *testing.T) {
	w := lowUtilTestWorkload("w", "a")
	src := &fakeGPUWindow{err: fmt.Errorf("cluster c1: %w", gpuutilization.ErrStale)}
	r, cl, _ := newLowUtilTestController(t, src, lowUtilTestWorkspace(lowUtilPolicy(v1.LowUtilizationAverage)), w)
	before := testutil.ToFloat64(jmmetrics.LowUtilClusterSkippedTotal.WithLabelValues("c1", "stale"))

	r.runOnce(context.Background())

	assert.Equal(t, testutil.ToFloat64(jmmetrics.LowUtilClusterSkippedTotal.WithLabelValues("c1", "stale")), before+1)
	got, err := getLowUtilWorkload(t, cl, "w")
	assert.NilError(t, err)
	_, detected := got.Annotations[v1.WorkloadLowUtilDetectedAtAnnotation]
	assert.Assert(t, !detected, "a stale cluster decides nothing")
}

// gpuUtilizationCluster serves the GPUUtilization kind with the given objects.
func gpuUtilizationCluster(objects ...*v1.GPUUtilization) gpuutilization.Clients {
	amd := amdfake.NewSimpleClientset() //nolint:staticcheck
	amd.Resources = []*metav1.APIResourceList{{GroupVersion: "amd.com/v1", APIResources: []metav1.APIResource{{Name: "gpuutilizations", Namespaced: true}}}}
	for _, o := range objects {
		_ = amd.Tracker().Add(o)
	}
	return gpuutilization.Clients{AMD: amd, Kube: kubefake.NewClientset()}
}

func TestLowUtilReadsTheObjectsOfAClusterThatHasThem(t *testing.T) {
	w := lowUtilTestWorkload("w", "a")
	observed := time.Now()
	idle := &v1.GPUUtilization{
		ObjectMeta: metav1.ObjectMeta{Name: v1.GPUUtilizationWorkloadName("w-uid"), Namespace: v1.GPUUtilizationNamespace},
		Status: v1.GPUUtilizationStatus{
			Subject:    v1.GPUUtilizationSubject{Kind: v1.GPUUtilizationSubjectWorkload, SafeUID: "w-uid"},
			ObservedAt: metav1.NewTime(observed), Step: "1m",
			Windows: []v1.GPUUtilizationWindow{{Window: "60m", Max: 1, Avg: 0.5, Samples: 60, ExpectedSamples: 60}},
		},
	}
	clusters := map[string]gpuutilization.Clients{"c1": gpuUtilizationCluster(idle)}
	reader := gpuutilization.NewReader(func(cluster string) (any, gpuutilization.Clients, error) {
		c, ok := clusters[cluster]
		if !ok {
			return nil, gpuutilization.Clients{}, errors.New("no client")
		}
		return c.AMD, c, nil
	})
	t.Cleanup(reader.Close)
	robust := &fakeGPUWindow{}
	r, cl, _ := newLowUtilTestController(t, &gpuutilization.WindowSource{Reader: reader, Fallback: robust},
		lowUtilTestWorkspace(lowUtilPolicy(v1.LowUtilizationAverage)), w)

	r.runOnce(context.Background())

	assert.Equal(t, len(robust.calls), 0, "a cluster with fresh objects does not ask Robust")
	got, err := getLowUtilWorkload(t, cl, "w")
	assert.NilError(t, err)
	_, detected := got.Annotations[v1.WorkloadLowUtilDetectedAtAnnotation]
	assert.Assert(t, detected, "the idle 1h window of the object is judged as Robust's was")

	// Without objects the cluster is asked through Robust, as before.
	clusters["c1"] = gpuUtilizationCluster()
	r.runOnce(context.Background())
	assert.Equal(t, len(robust.calls), 1)
}

// recordedWindows keeps what was written, by cluster.
type recordedWindows map[string][]string

func (r recordedWindows) Write(_ context.Context, cluster string, windows []string) error {
	r[cluster] = windows
	return nil
}

func TestLowUtilWritesEveryRuleWindowOfItsClustersWorkspaces(t *testing.T) {
	train := lowUtilPolicy(v1.LowUtilizationAverage)
	infer := lowUtilPolicy(v1.LowUtilizationAverage)
	infer.Rules = []v1.LowUtilizationRule{{Threshold: 5, Window: "30m"}, {Threshold: 10, Window: "2h"}}
	ws1 := lowUtilTestWorkspace(train)
	ws1.Spec.Cluster = "c1"
	ws1.policies[v1.InferScope] = infer
	ws2 := lowUtilTestWorkspace(train)
	ws2.Name, ws2.Spec.Cluster = "ws2", "c1"
	disabled := lowUtilPolicy(v1.LowUtilizationAverage)
	disabled.Rules, disabled.Disabled = []v1.LowUtilizationRule{{Threshold: 5, Window: "6h"}}, true
	ws3 := lowUtilTestWorkspace(disabled)
	ws3.Name, ws3.Spec.Cluster = "ws3", "c2"
	ws4 := lowUtilTestWorkspace(train)
	ws4.Name = "no-cluster"

	r, _, _ := newLowUtilTestController(t, &fakeGPUWindow{}, ws1, ws2, ws3, ws4)
	written := recordedWindows{}
	r.windows = written
	r.writeWindows(context.Background())

	for _, w := range written {
		sort.Strings(w)
	}
	assert.DeepEqual(t, map[string][]string(written), map[string][]string{
		"c1": {"1h", "2h", "30m"},
		"c2": {},
	})
}

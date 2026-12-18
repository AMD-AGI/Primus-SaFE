/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	siteTestPool      = "pool-a"
	siteTestNodeClass = "gpu-8"
)

// siteTestPoolObject builds a GPUPool of the namespace of knownTestPod with a node class, one QoS,
// a shared account and a capacity condition.
func siteTestPoolObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "autopilot.amd.com/v1alpha1",
		"kind":       "GPUPool",
		"metadata":   map[string]interface{}{"name": siteTestPool},
		"spec": map[string]interface{}{
			"namespace":      knownTestPod("").Namespace,
			"nodeClass":      siteTestNodeClass,
			"rotateAccounts": []interface{}{knownTestAccount},
			"layout":         map[string]interface{}{"qosLadder": []interface{}{map[string]interface{}{"qos": knownTestQoS}}},
		},
		"status": map[string]interface{}{"conditions": []interface{}{
			"not a condition",
			map[string]interface{}{"type": "Ready", "reason": "Ready", "message": "reconciled"},
			map[string]interface{}{"type": poolCapacityCondition, "reason": "BelowLimits", "message": "1.00 of maxRunning 60 machines held"},
		}},
	}}
}

// siteTestNodeClassObject builds a NodeClass of 8 GPUs and 236 CPUs.
func siteTestNodeClassObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "autopilot.amd.com/v1alpha1",
		"kind":       "NodeClass",
		"metadata":   map[string]interface{}{"name": siteTestNodeClass},
		"spec":       map[string]interface{}{"capacity": map[string]interface{}{"gpuCount": int64(8), "cpuMillis": int64(236000)}},
	}}
}

// siteTestDynamicClient returns a dynamic client that holds the objects.
func siteTestDynamicClient(objects ...runtime.Object) dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gpuPoolGVR: "GPUPoolList", nodeClassGVR: "NodeClassList"}, objects...)
}

// TestRequestLines checks that a Pending workload states its request and age, and other phases state nothing.
func TestRequestLines(t *testing.T) {
	now := time.Now()
	pending := func(resources ...v1.WorkloadResource) *v1.Workload {
		w := &v1.Workload{}
		w.CreationTimestamp = metav1.NewTime(now.Add(-200 * time.Minute))
		w.Status.Phase = v1.WorkloadPending
		w.Spec.Resources = resources
		return w
	}
	running := pending(v1.WorkloadResource{Replica: 1, GPU: "8"})
	running.Status.Phase = v1.WorkloadRunning
	notCreated := pending(v1.WorkloadResource{Replica: 2, CPU: "4", Memory: "8Gi", GPU: "0"})
	notCreated.CreationTimestamp = metav1.Time{}

	tests := []struct {
		name     string
		workload *v1.Workload
		want     []string
	}{
		{name: "no workload"},
		{name: "another phase", workload: running},
		{
			name:     "a request with a GPU",
			workload: pending(v1.WorkloadResource{Replica: 1, GPU: "8", CPU: "192", Memory: "1600Gi"}),
			want: []string{
				"requested: 1 replica(s), each 8 GPU, 192 CPU, 1600Gi memory",
				"created 3h ago, at " + now.Add(-200*time.Minute).UTC().Format(time.RFC3339),
			},
		},
		{
			name:     "two roles, one of them empty",
			workload: pending(v1.WorkloadResource{Replica: 1, CPU: "8"}, v1.WorkloadResource{Replica: 4}),
			want: []string{
				"requested: 1 replica(s), each 8 CPU",
				"created 3h ago, at " + now.Add(-200*time.Minute).UTC().Format(time.RFC3339),
			},
		},
		{
			name:     "no creation time and no GPU",
			workload: notCreated,
			want:     []string{"requested: 2 replica(s), each 4 CPU, 8Gi memory"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, requestLines(tt.workload, now))
		})
	}
}

// TestSiteContextLinesOf checks that the pool and the submit account are stated only for pods that wait for a node.
func TestSiteContextLinesOf(t *testing.T) {
	waiting := knownTestPod("")
	waiting.Annotations = map[string]string{submittedAsAnnotation: knownTestAccount}
	ownAccount := knownTestPod("")
	ownAccount.Annotations = map[string]string{submittedAsAnnotation: "someone"}
	poolWithoutClass := siteTestPoolObject()
	unstructured.RemoveNestedField(poolWithoutClass.Object, "spec", "nodeClass")
	unstructured.RemoveNestedField(poolWithoutClass.Object, "status")

	tests := []struct {
		name    string
		pod     *corev1.Pod
		objects []runtime.Object
		want    []string
	}{
		{name: "a bound pod", pod: knownTestPod("node-1"), objects: []runtime.Object{siteTestPoolObject()}},
		{
			name:    "a waiting pod of a pool",
			pod:     waiting,
			objects: []runtime.Object{siteTestPoolObject(), siteTestNodeClassObject()},
			want: []string{
				"pool pool-a capacity BelowLimits: 1.00 of maxRunning 60 machines held",
				"pool pool-a nodes each have 8 GPU, 236 CPU",
				"pool pool-a submits under QoS " + knownTestQoS,
				"pod/" + waiting.Name + " is submitted to the site as account " + knownTestAccount + ", a shared account of the pool",
			},
		},
		{
			name:    "a pool with no node class and no conditions",
			pod:     ownAccount,
			objects: []runtime.Object{poolWithoutClass},
			want: []string{
				"pool pool-a submits under QoS " + knownTestQoS,
				"pod/" + ownAccount.Name + " is submitted to the site as account someone",
			},
		},
		{
			name:    "a node class that does not exist",
			pod:     knownTestPod(""),
			objects: []runtime.Object{siteTestPoolObject()},
			want: []string{
				"pool pool-a capacity BelowLimits: 1.00 of maxRunning 60 machines held",
				"pool pool-a submits under QoS " + knownTestQoS,
			},
		},
		{
			name: "no pool of the namespace",
			pod:  waiting,
			want: []string{"pod/" + waiting.Name + " is submitted to the site as account " + knownTestAccount},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := siteContextLinesOf(context.Background(), k8sfake.NewSimpleClientset(tt.pod),
				siteTestDynamicClient(tt.objects...), knownTestWorkload)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("no dynamic client", func(t *testing.T) {
		got := siteContextLinesOf(context.Background(), k8sfake.NewSimpleClientset(waiting), nil, knownTestWorkload)
		assert.Equal(t, []string{"pod/" + waiting.Name + " is submitted to the site as account " + knownTestAccount}, got)
	})
	t.Run("no data plane", func(t *testing.T) {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: knownTestWorkload}}
		assert.Empty(t, (&Handler{}).siteContextLines(context.Background(), w))
	})
}

// TestSummaryOrKeepsTheCauseAndTheDetail checks that a reply is split into its first line and the lines after it.
func TestSummaryOrKeepsTheCauseAndTheDetail(t *testing.T) {
	tests := []struct {
		name   string
		reply  string
		err    error
		reason string
		detail string
	}{
		{name: "one line", reply: "It waits for an image that cannot be pulled.", reason: "It waits for an image that cannot be pulled."},
		{
			name:   "a cause and detail lines",
			reply:  "\nIt waits in the queue of pool pool-a.\n\n  The pool holds 1 of 60 machines.\nIt asks for 8 GPU   and has waited 3h.\n",
			reason: "It waits in the queue of pool pool-a.",
			detail: "The pool holds 1 of 60 machines.\nIt asks for 8 GPU and has waited 3h.",
		},
		{name: "an empty reply", reply: " \n ", reason: "the fallback fact"},
		{name: "a failed summary", reply: "ignored", err: errors.New("unavailable"), reason: "the fallback fact"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := summaryOr("evidence", "the fallback fact", func(string) (string, error) { return tt.reply, tt.err })
			reason, detail := pendingReasonParts(got)
			assert.Equal(t, tt.reason, reason)
			assert.Equal(t, tt.detail, detail)
		})
	}
}

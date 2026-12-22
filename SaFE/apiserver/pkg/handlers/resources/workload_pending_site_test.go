/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

const (
	siteTestPool         = "pool-a"
	siteTestNodeClass    = "gpu-8"
	siteTestCapacityLine = "pool pool-a capacity AtCapacity=False, BelowLimits: 1.00 of maxRunning 60 machines held"
	siteTestGPUResource  = "amd.com/gpu"
	siteTestNodeLine     = "pool pool-a nodes each have 8 GPU, 236 CPU"
	siteTestLimitLine    = "pod/" + knownTestWorkload + "-master-0 has no node requested for it: it waits for room in pool pool-a, " +
		"which has reached its own limit and requests no further node until it holds fewer"
	siteTestRequestedLine = "pod/" + knownTestWorkload + "-master-0 already has a node requested for it: " +
		"it does not wait for room in pool pool-a, though the pool has reached its own limit"
	siteTestSharedLine = "pool pool-a has not reached its own limits and the workload has left the Primus-SaFE queue: " +
		"the wait is in the queue of the site's scheduler, for a free node"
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
			map[string]interface{}{"type": poolCapacityCondition, "status": "False", "reason": "BelowLimits",
				"message": "1.00 of maxRunning 60 machines held"},
		}},
	}}
}

// siteTestNodeClassObject builds a NodeClass of 8 GPUs and 236 CPUs.
func siteTestNodeClassObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "autopilot.amd.com/v1alpha1",
		"kind":       "NodeClass",
		"metadata":   map[string]interface{}{"name": siteTestNodeClass},
		"spec": map[string]interface{}{"capacity": map[string]interface{}{
			"gpuCount": int64(8), "gpuResource": siteTestGPUResource, "cpuMillis": int64(236000)}},
	}}
}

// siteTestQueuedPod returns a pod of the test workload whose node is queued at the site, asking for the
// GPUs and CPUs.
func siteTestQueuedPod(gpus, cpus string) *corev1.Pod {
	pod := knownTestPod("")
	pod.Status.Conditions = []corev1.PodCondition{{Type: commonworkload.NodeProvisioningConditionType,
		Status: corev1.ConditionFalse, Reason: string(commonworkload.QueuedAtSite)}}
	pod.Spec.Containers = []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
		siteTestGPUResource: resource.MustParse(gpus), corev1.ResourceCPU: resource.MustParse(cpus)}}}}
	return pod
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
	wholeNode := siteTestQueuedPod("8", "236")
	otherPool := siteTestPoolObject()
	otherPool.SetName("pool-b")
	assert.NoError(t, unstructured.SetNestedField(otherPool.Object, "another-namespace", "spec", "namespace"))
	heldBack := knownTestPod("")
	heldBack.Status.Conditions = []corev1.PodCondition{{Type: commonworkload.NodeProvisioningConditionType,
		Status: corev1.ConditionFalse, Reason: string(commonworkload.NodeRequestHeld)}}
	fullPool := siteTestPoolObject()
	assert.NoError(t, unstructured.SetNestedSlice(fullPool.Object, []interface{}{
		map[string]interface{}{"type": poolCapacityCondition, "status": "True", "reason": "MaxRunning"}}, "status", "conditions"))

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
				siteTestCapacityLine,
				siteTestNodeLine,
				"pool pool-a submits under QoS " + knownTestQoS,
				"pod/" + waiting.Name + " is submitted to the site as account " + knownTestAccount + ", a shared account of the pool",
			},
		},
		{
			name:    "a queued pod that asks for a whole node of a pool below its limits",
			pod:     wholeNode,
			objects: []runtime.Object{otherPool, siteTestPoolObject(), siteTestNodeClassObject()},
			want: []string{
				siteTestCapacityLine,
				siteTestNodeLine,
				"pool pool-a submits under QoS " + knownTestQoS,
				"pod/" + wholeNode.Name + " asks for all 8 GPU and all 236 CPU of one node: it starts only on a node where they are all free",
				siteTestSharedLine + "; 1 other pool(s) draw the same kind of node from the site",
			},
		},
		{
			name:    "a pod with no node requested, of a pool at its limit",
			pod:     heldBack,
			objects: []runtime.Object{fullPool, siteTestNodeClassObject()},
			want: []string{
				"pool pool-a capacity AtCapacity=True, MaxRunning",
				siteTestNodeLine,
				"pool pool-a submits under QoS " + knownTestQoS,
				siteTestLimitLine,
			},
		},
		{
			name:    "a pod not told why it waits, of a pool at its limit",
			pod:     knownTestPod(""),
			objects: []runtime.Object{fullPool, siteTestNodeClassObject()},
			want: []string{
				"pool pool-a capacity AtCapacity=True, MaxRunning",
				siteTestNodeLine,
				"pool pool-a submits under QoS " + knownTestQoS,
			},
		},
		{
			name:    "a queued pod of a pool at its limit",
			pod:     siteTestQueuedPod("1", "8"),
			objects: []runtime.Object{fullPool, siteTestNodeClassObject()},
			want: []string{
				"pool pool-a capacity AtCapacity=True, MaxRunning",
				siteTestNodeLine,
				"pool pool-a submits under QoS " + knownTestQoS,
				siteTestRequestedLine,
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
				siteTestCapacityLine,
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

// TestPoolCapacityOf checks that the capacity condition is stated with its status, and that an empty one states nothing.
func TestPoolCapacityOf(t *testing.T) {
	tests := []struct {
		name      string
		condition map[string]interface{}
		want      string
	}{
		{
			name:      "status, reason and message",
			condition: map[string]interface{}{"status": "True", "reason": "MaxRunning", "message": "60.00 of maxRunning 60 machines held"},
			want:      "AtCapacity=True, MaxRunning: 60.00 of maxRunning 60 machines held",
		},
		{name: "a status alone", condition: map[string]interface{}{"status": "False"}, want: "AtCapacity=False"},
		{name: "a reason alone", condition: map[string]interface{}{"reason": "BelowLimits"}, want: "BelowLimits"},
		{name: "an empty condition", condition: map[string]interface{}{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.condition["type"] = poolCapacityCondition
			pool := &unstructured.Unstructured{Object: map[string]interface{}{
				"status": map[string]interface{}{"conditions": []interface{}{tt.condition}},
			}}
			assert.Equal(t, tt.want, poolCapacityOf(pool))
			assert.Equal(t, tt.want == "", len(poolLines(poolFacts{name: siteTestPool, capacity: poolCapacityOf(pool)}, nodeSize{})) == 0)
		})
	}
}

// TestNodeSizeWords checks that a node class is stated with its GPUs, its CPUs as they are, whole or not,
// and its memory.
func TestNodeSizeWords(t *testing.T) {
	tests := []struct {
		millis int64
		memory int64
		want   string
	}{
		{millis: 236000, want: "8 GPU, 236 CPU"},
		{millis: 1500, want: "8 GPU, 1.5 CPU"},
		{millis: 500, memory: 2048 << 30, want: "8 GPU, 0.5 CPU, 2048Gi memory"},
		{millis: 236000, memory: 2659249553408, want: "8 GPU, 236 CPU, 2476.6Gi memory"},
	}
	for _, tt := range tests {
		nodeClass := siteTestNodeClassObject()
		assert.NoError(t, unstructured.SetNestedField(nodeClass.Object, tt.millis, "spec", "capacity", "cpuMillis"))
		assert.NoError(t, unstructured.SetNestedField(nodeClass.Object, tt.memory, "spec", "capacity", "memoryBytes"))
		assert.Equal(t, tt.want, readNodeSize(context.Background(), siteTestDynamicClient(nodeClass), siteTestNodeClass).words())
	}
	assert.Empty(t, readNodeSize(context.Background(), siteTestDynamicClient(), siteTestNodeClass).words())
}

// TestWholeNodeLine checks that a pod is said to need a whole node only when what the scheduler counts for it,
// init containers, sidecars, a pod-level request and overhead included, is every GPU or every CPU of one, that
// a pod asking for more than a node holds is said to fit none, and that a node of unknown size says nothing.
func TestWholeNodeLine(t *testing.T) {
	node := nodeSize{gpus: 8, gpuResource: siteTestGPUResource, cpuMillis: 236000}
	name := knownTestPod("").Name
	requests := func(gpus, cpus string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{
			siteTestGPUResource: resource.MustParse(gpus), corev1.ResourceCPU: resource.MustParse(cpus)}}
	}
	always := corev1.ContainerRestartPolicyAlways
	everyGPU := "pod/" + name + " asks for all 8 GPU of one node: it starts only on a node where they are all free"
	everyCPU := "pod/" + name + " asks for all 236 CPU of one node: it starts only on a node where they are all free"
	podLevel := func(cpus string) func(pod *corev1.Pod) {
		return func(pod *corev1.Pod) {
			pod.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpus)}}
		}
	}
	tests := []struct {
		name   string
		gpus   string
		cpus   string
		node   nodeSize
		mutate func(pod *corev1.Pod)
		want   string
	}{
		{name: "every GPU", gpus: "8", cpus: "128", node: node, want: everyGPU},
		{name: "every CPU", gpus: "4", cpus: "236", node: node, want: everyCPU},
		{name: "part of a node", gpus: "4", cpus: "96", node: node},
		{name: "a node of unknown size", gpus: "8", cpus: "236"},
		{
			name: "an init container that asks for every GPU", gpus: "1", cpus: "8", node: node, want: everyGPU,
			mutate: func(pod *corev1.Pod) {
				pod.Spec.InitContainers = []corev1.Container{{Name: "warm-up", Resources: requests("8", "4")}}
			},
		},
		{
			name: "a sidecar that fills the node with the main container", gpus: "6", cpus: "100", node: node, want: everyGPU,
			mutate: func(pod *corev1.Pod) {
				pod.Spec.InitContainers = []corev1.Container{
					{Name: "sidecar", RestartPolicy: &always, Resources: requests("2", "4")},
					{Name: "warm-up", Resources: requests("1", "4")},
				}
			},
		},
		{
			name: "an overhead that fills the CPUs", gpus: "4", cpus: "235", node: node, want: everyCPU,
			mutate: func(pod *corev1.Pod) {
				pod.Spec.Overhead = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
			},
		},
		{name: "a pod-level request for every CPU", gpus: "4", cpus: "1", node: node, want: everyCPU, mutate: podLevel("236")},
		{name: "a pod-level request above a node", gpus: "4", cpus: "1", node: node, mutate: podLevel("300"),
			want: "pod/" + name + " asks for more than one node holds (300 CPU where a node has 236): no node of the pool fits it"},
		{name: "a pod-level request below its containers' sum", gpus: "4", cpus: "236", node: node, mutate: podLevel("100")},
		{name: "more GPUs than a node holds", gpus: "9", cpus: "236", node: node,
			want: "pod/" + name + " asks for more than one node holds (9 GPU where a node has 8): no node of the pool fits it"},
		{name: "more of both than a node holds", gpus: "16", cpus: "236500m", node: node,
			want: "pod/" + name + " asks for more than one node holds (16 GPU where a node has 8, 236.5 CPU where a node has 236): no node of the pool fits it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := siteTestQueuedPod(tt.gpus, tt.cpus)
			if tt.mutate != nil {
				tt.mutate(pod)
			}
			assert.Equal(t, tt.want, wholeNodeLine(pod, tt.node))
		})
	}
}

// TestPoolLimitLine checks that a pod of a pool at its limit is said to wait for room in the pool when it is told
// that no node is requested for it, and not to wait for it when a node is requested for it, and that a pod not
// told why it waits and other pools say nothing.
func TestPoolLimitLine(t *testing.T) {
	atLimit := poolFacts{name: siteTestPool, capacity: poolAtLimit + ", MaxRunning"}
	held := siteTestQueuedPod("8", "236")
	held.Status.Conditions[0].Reason = string(commonworkload.NodeRequestHeld)
	assert.Equal(t, siteTestLimitLine, poolLimitLine(held, atLimit))
	assert.Empty(t, poolLimitLine(knownTestPod(""), atLimit))
	assert.Equal(t, siteTestRequestedLine, poolLimitLine(siteTestQueuedPod("8", "236"), atLimit))
	assert.Empty(t, poolLimitLine(held, poolFacts{name: siteTestPool, capacity: poolBelowLimits}))
	assert.Empty(t, poolLimitLine(held, poolFacts{name: siteTestPool}))
}

// TestSharedSiteLine checks that the wait is said to be for the site once for a pool, only for a pod whose
// node is queued there and a pool below its limits.
func TestSharedSiteLine(t *testing.T) {
	below := poolFacts{name: siteTestPool, capacity: poolBelowLimits}
	queued := siteTestQueuedPod("8", "236")
	pool := &sitePool{facts: below}
	assert.Equal(t, siteTestSharedLine, sharedSiteLine(queued, pool))
	assert.Empty(t, sharedSiteLine(queued, pool))
	assert.Empty(t, sharedSiteLine(knownTestPod(""), &sitePool{facts: below}))
	assert.Empty(t, sharedSiteLine(queued, &sitePool{facts: poolFacts{name: siteTestPool}}))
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
		{
			name:   "a cause and a detail over their limits",
			reply:  strings.Repeat("c", pendingReasonSentenceLimit+50) + "\n" + strings.Repeat("d", pendingReasonDetailLimit+50),
			reason: strings.Repeat("c", pendingReasonSentenceLimit),
			detail: strings.Repeat("d", pendingReasonDetailLimit),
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

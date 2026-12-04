/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func releaseMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{releaseInstanceLabel: "vm"}, Generation: 1}
}

func readyPod(name string, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{ObjectMeta: releaseMeta(name), Status: corev1.PodStatus{
		Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
	}}
}

func TestPodsNotReady(t *testing.T) {
	opts := metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=vm"}
	done := &corev1.Pod{ObjectMeta: releaseMeta("migrate"), Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}
	other := readyPod("other", false)
	other.Labels = map[string]string{releaseInstanceLabel: "pg"}

	kube := kubefake.NewSimpleClientset(readyPod("vm-0", true), done, other)
	reason, err := podsNotReady(context.Background(), kube, "ns", opts)
	require.NoError(t, err)
	assert.Empty(t, reason, "completed pods and pods of other releases do not count")

	kube = kubefake.NewSimpleClientset(readyPod("vm-0", true), readyPod("vm-1", false))
	reason, err = podsNotReady(context.Background(), kube, "ns", opts)
	require.NoError(t, err)
	assert.Equal(t, "pod vm-1 is not ready", reason)

	failed := readyPod("vm-2", false)
	failed.Status.Phase = corev1.PodFailed
	assert.Equal(t, "pod vm-2 failed", podNotReady(failed), "a bare Pod that failed counts")

	controlled := func(kind string, phase corev1.PodPhase) *corev1.Pod {
		pod := readyPod("vm-3", false)
		pod.Status.Phase = phase
		yes := true
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: kind, Name: "vm", Controller: &yes}}
		return pod
	}
	assert.Empty(t, podNotReady(controlled("Job", corev1.PodFailed)), "a failed attempt of a Job that is retried")
	assert.Empty(t, podNotReady(controlled("Job", corev1.PodRunning)), "a Job's Pod is the Job's to check")
	assert.Empty(t, podNotReady(controlled("ReplicaSet", corev1.PodFailed)), "an evicted Pod its ReplicaSet replaces")
	assert.Equal(t, "pod vm-3 is not ready", podNotReady(controlled("ReplicaSet", corev1.PodRunning)))
}

func TestWorkloadsNotReady(t *testing.T) {
	three := int32(3)
	opts := metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=vm"}

	deploy := &appsv1.Deployment{ObjectMeta: releaseMeta("vmselect"), Spec: appsv1.DeploymentSpec{Replicas: &three},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, UpdatedReplicas: 3, AvailableReplicas: 3}}
	sts := &appsv1.StatefulSet{ObjectMeta: releaseMeta("vmstorage"), Spec: appsv1.StatefulSetSpec{Replicas: &three},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdatedReplicas: 3, ReadyReplicas: 3}}
	ds := &appsv1.DaemonSet{ObjectMeta: releaseMeta("vmagent"),
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 4, UpdatedNumberScheduled: 4, NumberAvailable: 4}}

	kube := kubefake.NewSimpleClientset(deploy, sts, ds)
	reason, err := workloadsNotReady(context.Background(), kube, "ns", opts)
	require.NoError(t, err)
	assert.Empty(t, reason)

	stale := deploy.DeepCopy()
	stale.Generation = 2
	assert.Equal(t, "deployment vmselect has 3 of 3 replicas available", deploymentNotReady(stale), "a spec change not yet observed is not ready")

	rolling := sts.DeepCopy()
	rolling.Status.ReadyReplicas = 2
	assert.Equal(t, "statefulset vmstorage has 2 of 3 replicas ready", statefulSetNotReady(rolling))

	partial := ds.DeepCopy()
	partial.Status.NumberAvailable = 3
	kube = kubefake.NewSimpleClientset(deploy, sts, partial)
	reason, err = workloadsNotReady(context.Background(), kube, "ns", opts)
	require.NoError(t, err)
	assert.Equal(t, "daemonset vmagent has 3 of 4 pods available", reason)
}

func TestCRDsNotEstablished(t *testing.T) {
	crd := func(name, established string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]interface{}{"name": name, "labels": map[string]interface{}{releaseInstanceLabel: "vm"}},
			"status": map[string]interface{}{"conditions": []interface{}{
				map[string]interface{}{"type": "Established", "status": established},
			}},
		}}
		return u
	}
	opts := metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=vm"}
	listKinds := map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds,
		crd("vmclusters.operator.victoriametrics.com", "True"), crd("vmagents.operator.victoriametrics.com", "False"))
	reason, err := crdsNotEstablished(context.Background(), dyn, opts)
	require.NoError(t, err)
	assert.Equal(t, "crd vmagents.operator.victoriametrics.com is not established", reason)
}

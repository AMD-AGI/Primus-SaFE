/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
)

const vkLabel = "type=virtual-kubelet"

func testPod(labels map[string]string, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", Labels: labels},
		Spec:       corev1.PodSpec{NodeName: nodeName},
	}
}

func testNode(labels map[string]string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "vk-1", Labels: labels}}
}

func TestWanted(t *testing.T) {
	wl := map[string]string{doc.WorkloadIDLabel: "wl-1"}
	vk := map[string]string{"type": "virtual-kubelet"}

	tests := []struct {
		name  string
		pod   *corev1.Pod
		node  *corev1.Node
		label string
		want  bool
	}{
		{"vk pod with workload label", testPod(wl, "vk-1"), testNode(vk), vkLabel, true},
		{"pod without workload label", testPod(map[string]string{"app": "x"}, "vk-1"), testNode(vk), vkLabel, false},
		{"pod with empty workload label", testPod(map[string]string{doc.WorkloadIDLabel: ""}, "vk-1"), testNode(vk), vkLabel, false},
		{"pod on non-vk node", testPod(wl, "gpu-1"), testNode(map[string]string{"type": "gpu"}), vkLabel, false},
		{"node without labels", testPod(wl, "gpu-1"), testNode(nil), vkLabel, false},
		{"unscheduled pod", testPod(wl, ""), testNode(vk), vkLabel, false},
		{"nil node", testPod(wl, "vk-1"), nil, vkLabel, false},
		{"nil pod", nil, testNode(vk), vkLabel, false},
		{"key-only label matches any value", testPod(wl, "vk-1"), testNode(map[string]string{"type": "anything"}), "type", true},
		{"key-only label absent", testPod(wl, "vk-1"), testNode(map[string]string{"kind": "vk"}), "type", false},
		{"wrong value", testPod(wl, "vk-1"), testNode(map[string]string{"type": "gpu"}), vkLabel, false},
		{"empty node label", testPod(wl, "vk-1"), testNode(vk), "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Wanted(tc.pod, tc.node, tc.label); got != tc.want {
				t.Errorf("Wanted() = %v, want %v", got, tc.want)
			}
		})
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A container with no image in its spec takes the one its status reports, and a waiting container records why.
func TestPodContainersTakeTheStatusImageAndTheWaitingReason(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "main", Image: "train:3",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "no such image"}},
		}}},
	}
	cs := podContainers(pod)
	if len(cs) != 1 || cs[0].Image != "train:3" || cs[0].Current == nil || cs[0].Current.State != ContainerWaiting ||
		cs[0].Current.Reason != "ImagePullBackOff" || cs[0].Current.Message != "no such image" {
		t.Fatalf("containers = %+v", cs)
	}
	if s := containerState(corev1.ContainerState{}); s != nil {
		t.Errorf("a state the kubelet has not reported = %+v", s)
	}
}

func TestPodStateOfEveryPhase(t *testing.T) {
	for phase, want := range map[corev1.PodPhase]string{
		corev1.PodRunning: "RUNNING", corev1.PodSucceeded: "COMPLETED", corev1.PodFailed: "FAILED",
		"": "PENDING", corev1.PodPending: "PENDING", "Unknown": "Unknown",
	} {
		if got := podState(phase); got != want {
			t.Errorf("podState(%q) = %q, want %q", phase, got, want)
		}
	}
}

func TestPodIPFallsBackToPodIPs(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{PodIPs: []corev1.PodIP{{IP: " "}, {IP: "192.0.2.9"}}}}
	if ip := podIP(pod); ip != "192.0.2.9" {
		t.Errorf("ip = %q", ip)
	}
	if ip := podIP(&corev1.Pod{}); ip != "" {
		t.Errorf("a Pod without an address = %q", ip)
	}
}

func TestMainContainerFallsBackToTheFirst(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{MainContainerAnnotation: "gone"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "first"}, {Name: "second"}}},
	}
	if c := mainContainer(pod); c == nil || c.Name != "first" {
		t.Errorf("an annotation naming no container: %+v", c)
	}
	if c := mainContainer(&corev1.Pod{}); c != nil {
		t.Errorf("a Pod without containers: %+v", c)
	}
}

// A terminal Pod's end skips the containers that have not terminated and takes the main container's finish and code,
// over a container that finished first.
func TestPodEndSkipsRunningContainersAndPrefersTheMainOne(t *testing.T) {
	sidecarEnd := metav1.NewTime(now.Add(-time.Minute))
	mainEnd := metav1.NewTime(now.Add(-time.Second))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{MainContainerAnnotation: "main"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "sidecar"}, {Name: "logger"}, {Name: "main"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: sidecarEnd}}},
			{Name: "logger", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, FinishedAt: mainEnd}}},
		}},
	}
	end, code := podEnd(pod, now)
	if end == nil || !end.Equal(mainEnd.Time) || code == nil || *code != 137 {
		t.Fatalf("end %v code %v", end, code)
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if v := firstNonEmpty("", "", "b", "c"); v != "b" {
		t.Errorf("= %q", v)
	}
	if v := firstNonEmpty("", ""); v != "" {
		t.Errorf("all empty = %q", v)
	}
}

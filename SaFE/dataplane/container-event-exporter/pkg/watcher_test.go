/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestContainerFromFieldPath(t *testing.T) {
	for path, want := range map[string]string{
		"spec.containers{pytorch}":        "pytorch",
		"spec.initContainers{init-env}":   "init-env",
		"spec.ephemeralContainers{debug}": "debug",
		"spec.containers{}":               "",
		"spec.containers{broken":          "",
		"":                                "",
		"spec.nodeName":                   "",
		"status.containerStatuses{x}":     "",
	} {
		if got := containerFromFieldPath(path); got != want {
			t.Errorf("containerFromFieldPath(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestPodEventFillsThePodColumns(t *testing.T) {
	first := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", UID: "ev-1"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "job-master-0", UID: "pod-1",
			FieldPath: "spec.containers{pytorch}"},
		Type: "Warning", Reason: "BackOff", Message: "back-off restarting",
		FirstTimestamp: metav1.NewTime(first), LastTimestamp: metav1.NewTime(first.Add(time.Minute)), Count: 4,
		Source: corev1.EventSource{Component: "kubelet", Host: "node-1"},
	}
	ce := toContainerEvent(ev, time.Now())
	if ce.EventUID != "ev-1" || ce.PodName != "job-master-0" || ce.PodUID != "pod-1" || ce.ContainerName != "pytorch" {
		t.Errorf("pod columns = %+v", ce)
	}
	if ce.InvolvedKind != "Pod" || ce.InvolvedName != "job-master-0" || ce.InvolvedUID != "pod-1" {
		t.Errorf("involved columns = %+v", ce)
	}
	if !ce.FirstTimestamp.Equal(first) || !ce.LastTimestamp.Equal(first.Add(time.Minute)) || ce.Count != 4 || ce.SourceHost != "node-1" {
		t.Errorf("timestamps and count = %+v", ce)
	}
}

func TestControllerEventLeavesThePodColumnsEmpty(t *testing.T) {
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "team", UID: "ev-2"},
		InvolvedObject: corev1.ObjectReference{Kind: "PyTorchJob", Name: "job", UID: "job-uid", APIVersion: "kubeflow.org/v1"},
		Type:           "Normal", Reason: "SuccessfulCreatePod", Message: "Created pod: job-master-0",
		FirstTimestamp: metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)),
		Source:         corev1.EventSource{Component: "pytorchjob-controller"},
	}
	ce := toContainerEvent(ev, time.Now())
	if ce.PodName != "" || ce.PodUID != "" || ce.ContainerName != "" {
		t.Errorf("a controller's event filled the pod columns: %+v", ce)
	}
	if ce.InvolvedKind != "PyTorchJob" || ce.InvolvedName != "job" || ce.InvolvedUID != "job-uid" {
		t.Errorf("involved columns = %+v", ce)
	}
	if !ce.LastTimestamp.Equal(ce.FirstTimestamp) || ce.Count != 1 {
		t.Errorf("an event with no last timestamp or count = %+v", ce)
	}
}

func TestSeriesEventTakesTheSeriesCountAndTime(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ev := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "team", UID: "ev-3"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p", UID: "pod-3"},
		Type:           "Warning", Reason: "FailedScheduling",
		EventTime: metav1.NewMicroTime(at),
		Series:    &corev1.EventSeries{Count: 28, LastObservedTime: metav1.NewMicroTime(at.Add(30 * time.Minute))},
	}
	ce := toContainerEvent(ev, time.Now())
	if ce.Count != 28 || !ce.FirstTimestamp.Equal(at) || !ce.LastTimestamp.Equal(at.Add(30*time.Minute)) {
		t.Errorf("series event = %+v", ce)
	}
}

func TestLatestPerEventKeepsTheLastState(t *testing.T) {
	got := latestPerEvent([]ContainerEvent{
		{EventUID: "a", Count: 1}, {EventUID: "b", Count: 1}, {EventUID: "a", Count: 3}, {Count: 7}, {Count: 8},
	})
	if len(got) != 4 || got[0].EventUID != "a" || got[0].Count != 3 || got[1].EventUID != "b" || got[2].Count != 7 || got[3].Count != 8 {
		t.Errorf("latestPerEvent = %+v", got)
	}
}

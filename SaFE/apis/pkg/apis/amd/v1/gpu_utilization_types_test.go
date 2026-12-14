/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGPUUtilizationNames(t *testing.T) {
	if got := GPUUtilizationWorkloadName("5b8e2a10"); got != "workload-5b8e2a10" {
		t.Errorf("workload name = %q", got)
	}
	if got := GPUUtilizationNodeName("node-01"); got != "node-node-01" {
		t.Errorf("node name = %q", got)
	}
	w := &GPUUtilization{ObjectMeta: metav1.ObjectMeta{Name: "workload-x"}}
	n := &GPUUtilization{ObjectMeta: metav1.ObjectMeta{Name: "node-workload-x"}, Status: GPUUtilizationStatus{Subject: GPUUtilizationSubject{Kind: GPUUtilizationSubjectNode}}}
	if !w.IsWorkload() || n.IsWorkload() || (*GPUUtilization)(nil).IsWorkload() {
		t.Error("IsWorkload goes by the subject, then by the name")
	}
}

func TestGPUUtilizationWindowMatchesByDuration(t *testing.T) {
	g := &GPUUtilization{Status: GPUUtilizationStatus{Windows: []GPUUtilizationWindow{
		{Window: "5m", Samples: 5}, {Window: "90m", Samples: 90}, {Window: "2h", Samples: 120},
	}}}
	for d, want := range map[time.Duration]int{5 * time.Minute: 5, 90 * time.Minute: 90, 120 * time.Minute: 120} {
		if w := g.Window(d); w == nil || w.Samples != want {
			t.Errorf("window %v = %+v", d, w)
		}
	}
	if g.Window(time.Hour) != nil || g.Window(0) != nil || (*GPUUtilization)(nil).Window(time.Hour) != nil {
		t.Error("a window the object does not hold is nil")
	}
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", 3 * time.Hour: "3h", 90 * time.Second: "90s"} {
		if got := FormatGPUUtilizationWindow(d); got != want {
			t.Errorf("format %v = %q, want %q", d, got, want)
		}
	}
}

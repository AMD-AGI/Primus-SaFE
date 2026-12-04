/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAddonIsHealthy(t *testing.T) {
	cases := []struct {
		name        string
		generation  int64
		conditions  []metav1.Condition
		wantHealthy bool
		wantKnown   bool
	}{
		{name: "not probed yet"},
		{name: "unknown", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionUnknown}}},
		{name: "healthy", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionTrue}}, wantHealthy: true, wantKnown: true},
		{name: "unhealthy", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionFalse}}, wantKnown: true},
		{name: "other conditions only", conditions: []metav1.Condition{{Type: "Other", Status: metav1.ConditionTrue}}},
		{name: "healthy at an earlier generation", generation: 2,
			conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionTrue, ObservedGeneration: 1}}},
		{name: "healthy at the current generation", generation: 2,
			conditions:  []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionTrue, ObservedGeneration: 2}},
			wantHealthy: true, wantKnown: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &Addon{ObjectMeta: metav1.ObjectMeta{Generation: c.generation}, Status: AddonStatus{Conditions: c.conditions}}
			healthy, known := a.IsHealthy()
			if healthy != c.wantHealthy || known != c.wantKnown {
				t.Fatalf("got (%v, %v), want (%v, %v)", healthy, known, c.wantHealthy, c.wantKnown)
			}
		})
	}
	var nilAddon *Addon
	if healthy, known := nilAddon.IsHealthy(); healthy || known {
		t.Fatal("a nil Addon reported a health state")
	}
}

func TestAddonSetHealthy(t *testing.T) {
	a := &Addon{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
	a.SetHealthy(metav1.ConditionTrue, AddonHealthyReasonHealthy, "")
	if healthy, known := a.IsHealthy(); !healthy || !known {
		t.Fatalf("got (%v, %v) after SetHealthy(True)", healthy, known)
	}
	a.Generation = 4
	if _, known := a.IsHealthy(); known {
		t.Fatal("a spec change kept the old probe result")
	}
	a.SetHealthy(metav1.ConditionUnknown, AddonHealthyReasonReleaseNotFound, "the helm release is not installed")
	if len(a.Status.Conditions) != 1 || a.Status.Conditions[0].ObservedGeneration != 4 {
		t.Fatalf("got %+v", a.Status.Conditions)
	}
}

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
		conditions  []metav1.Condition
		wantHealthy bool
		wantKnown   bool
	}{
		{name: "not probed yet"},
		{name: "unknown", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionUnknown}}},
		{name: "healthy", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionTrue}}, wantHealthy: true, wantKnown: true},
		{name: "unhealthy", conditions: []metav1.Condition{{Type: AddonConditionHealthy, Status: metav1.ConditionFalse}}, wantKnown: true},
		{name: "other conditions only", conditions: []metav1.Condition{{Type: "Other", Status: metav1.ConditionTrue}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := &Addon{Status: AddonStatus{Conditions: c.conditions}}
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

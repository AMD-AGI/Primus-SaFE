/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func minutes(n int) *metav1.Duration {
	return &metav1.Duration{Duration: time.Duration(n) * time.Minute}
}

func TestFaultRuleSpecForAppliesTheOverridesOfTheCluster(t *testing.T) {
	yes, no, three := true, false, int32(3)
	rule := &FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Spec: FaultRuleSpec{
		Severity: AlertSeverityWarning,
		Sources: []FaultSource{
			{Name: "metric", Metric: &MetricRule{Expr: "up == 0", For: minutes(1)}, Action: FaultActionIsolate, Observe: true},
			{Name: "log", Log: &LogRule{Threshold: 1}},
			{Name: "check", NodeCondition: &NodeConditionSource{Check: "009"}},
		},
		Overrides: []FaultRuleOverride{
			{RecoverAfter: "1h"},
			{Clusters: []string{"a"}, Disabled: &yes, Severity: AlertSeverityCritical, Channels: []string{"oncall"}, Sources: []FaultSourceOverride{
				{Name: "metric", Observe: &no, For: minutes(10)}, {Name: "log", Threshold: &three, For: minutes(9)},
				{Name: "check", For: minutes(2)}, {Name: "gone", For: minutes(3)}}},
		},
	}}
	before := rule.DeepCopy()

	b := rule.SpecFor("b")
	if b.Disabled || b.Severity != AlertSeverityWarning || b.RecoverAfter != "1h" || b.Notification != nil || b.Source("metric").Wants() != "" {
		t.Errorf("cluster b has only the override for every cluster: %+v", b)
	}
	a := rule.SpecFor("a")
	if !a.Disabled || a.Severity != AlertSeverityCritical || a.RecoverAfter != "1h" || !reflect.DeepEqual(a.Notification.Channels, []string{"oncall"}) {
		t.Errorf("cluster a: %+v", a)
	}
	if m := a.Source("metric"); m.Wants() != FaultActionIsolate || m.Metric.For.Duration != 10*time.Minute {
		t.Errorf("the metric signal on a: %+v", m)
	}
	if a.Source("log").Log.Threshold != 3 || a.Source("check").NodeCondition.For.Duration != 2*time.Minute || a.Source("gone") != nil {
		t.Errorf("the other signals on a: %+v", a.Sources)
	}
	if !reflect.DeepEqual(before, rule) {
		t.Error("SpecFor changed the rule")
	}
}

func TestFaultRuleRecoverWaitAndID(t *testing.T) {
	for value, want := range map[string]struct {
		wait time.Duration
		ends bool
	}{"": {DefaultRecoverAfter, true}, "24h": {24 * time.Hour, true}, "0s": {0, true}, "x": {DefaultRecoverAfter, true}, RecoverNever: {0, false}} {
		if wait, ends := (&FaultRuleSpec{RecoverAfter: value}).RecoverWait(); wait != want.wait || ends != want.ends {
			t.Errorf("recoverAfter %q: %s, %v", value, wait, ends)
		}
	}
	rule := &FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "node-not-ready"}}
	if rule.RuleID() != "node-not-ready" {
		t.Errorf("the ID is the name by default: %s", rule.RuleID())
	}
	if rule.Spec.ID = "NotReady"; rule.RuleID() != "NotReady" {
		t.Errorf("the ID: %s", rule.RuleID())
	}
	if rule.Spec.HasRendered() {
		t.Error("a rule without metric and log signals is rendered nowhere")
	}
}

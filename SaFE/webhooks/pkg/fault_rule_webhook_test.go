/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"
	"time"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func nodeFaultRule(name string, change func(*v1.FaultRuleSpec)) *v1.FaultRule {
	rule := &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.FaultRuleSpec{
		Severity: v1.AlertSeverityCritical, Clusters: v1.SuiteClusterSelector{Names: []string{"c1"}},
		Subject: v1.FaultRuleSubject{Kind: v1.FaultSubjectNode},
		Sources: []v1.FaultSource{
			{Name: "metric", Metric: &v1.MetricRule{Expr: "up == 0"}, Action: v1.FaultActionIsolate, Observe: true},
			{Name: "check", NodeCondition: &v1.NodeConditionSource{Check: "009"}},
		},
	}}
	if change != nil {
		change(&rule.Spec)
	}
	return rule
}

func workloadFaultRule(change func(*v1.FaultRuleSpec)) *v1.FaultRule {
	return nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
		s.Subject.Kind = v1.FaultSubjectWorkload
		s.Sources = []v1.FaultSource{{Name: "cause", FailureCause: &v1.FailureCauseSource{Causes: []v1.FailureCause{v1.FailureNodeLost}}}}
		if change != nil {
			change(s)
		}
	})
}

func TestFaultRuleValidator(t *testing.T) {
	log := func(name string, window time.Duration) v1.FaultSource {
		return v1.FaultSource{Name: name, Log: &v1.LogRule{Source: v1.LogRuleEvent, Pattern: "x", PatternType: v1.LogPatternContains,
			TargetField: "reason", Threshold: 1, Window: metav1.Duration{Duration: window}}}
	}
	negative, yes, two := &metav1.Duration{Duration: -time.Second}, true, int32(2)
	override := func(o ...v1.FaultRuleOverride) *v1.FaultRule {
		return nodeFaultRule("r", func(s *v1.FaultRuleSpec) { s.Overrides = o })
	}
	source := func(o v1.FaultSourceOverride) *v1.FaultRule {
		return override(v1.FaultRuleOverride{Sources: []v1.FaultSourceOverride{o}})
	}
	add := func(x ...v1.FaultSource) *v1.FaultRule {
		return nodeFaultRule("r", func(s *v1.FaultRuleSpec) { s.Sources = append(s.Sources, x...) })
	}
	v := &FaultRuleValidator{Client: alertClient(t, teamsChannel("ops", "")), decoder: newDecoder(t)}
	for name, tc := range map[string]struct {
		rule *v1.FaultRule
		want string // empty when allowed
	}{
		"a node rule": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
			s.RecoverAfter = "24h"
			s.Notification = &v1.FaultNotification{Channels: []string{"ops"}, After: &metav1.Duration{Duration: time.Minute}}
			s.Sources = append(s.Sources, log("log", 5*time.Minute),
				v1.FaultSource{Name: "ready", NodeCondition: &v1.NodeConditionSource{Type: "Ready", Status: []string{"False", "Unknown"}}},
				v1.FaultSource{Name: "gpus", NodeCondition: &v1.NodeConditionSource{Type: v1.NodeConditionGPUMissing}})
			s.Overrides = []v1.FaultRuleOverride{{RecoverAfter: v1.RecoverNever}, {Clusters: []string{"c1"},
				Sources: []v1.FaultSourceOverride{{Name: "metric", Observe: &yes}, {Name: "log", Threshold: &two}}}}
		}), ""},
		"a workload rule": {workloadFaultRule(func(s *v1.FaultRuleSpec) {
			s.Workloads = &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.TrainScope}, Kinds: []string{"PyTorchJob"}}
		}), ""},
		"an expression that does not parse":       {add(v1.FaultSource{Name: "x", Metric: &v1.MetricRule{Expr: "up =="}}), "spec.sources[2].metric.expr"},
		"a negative for":                          {add(v1.FaultSource{Name: "x", Metric: &v1.MetricRule{Expr: "up", For: negative}}), "metric.for"},
		"a negative keepFiringFor":                {add(v1.FaultSource{Name: "x", Metric: &v1.MetricRule{Expr: "up", KeepFiringFor: negative}}), "metric.keepFiringFor"},
		"two log signals":                         {add(log("a", time.Minute), log("b", time.Minute)), "at most one log signal"},
		"a log window that is too long":           {add(log("a", 1000*time.Hour)), "log.window"},
		"a Kubernetes condition without a status": {add(v1.FaultSource{Name: "x", NodeCondition: &v1.NodeConditionSource{Type: "Ready"}}), "nodeCondition.status"},
		"a check with a status":                   {add(v1.FaultSource{Name: "x", NodeCondition: &v1.NodeConditionSource{Check: "001", Status: []string{"True"}}}), "nodeCondition.status"},
		"a condition with a negative for":         {add(v1.FaultSource{Name: "x", NodeCondition: &v1.NodeConditionSource{Check: "001", For: negative}}), "nodeCondition.for"},
		"a failure cause of a node":               {add(v1.FaultSource{Name: "x", FailureCause: &v1.FailureCauseSource{Causes: []v1.FailureCause{v1.FailureEvicted}}}), "is about a workload"},
		"observing nothing":                       {add(v1.FaultSource{Name: "x", Metric: &v1.MetricRule{Expr: "up"}, Observe: true}), "no action to observe"},
		"isolating a workload":                    {workloadFaultRule(func(s *v1.FaultRuleSpec) { s.Sources[0].Action = v1.FaultActionIsolate }), "only a node can be isolated"},
		"a node condition of a workload": {workloadFaultRule(func(s *v1.FaultRuleSpec) {
			s.Sources[0] = v1.FaultSource{Name: "x", NodeCondition: &v1.NodeConditionSource{Check: "001"}}
		}), "is about a node"},
		"workload types of a node rule": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) { s.Workloads = &v1.RuleWorkloads{Kinds: []string{"Job"}} }), "spec.workloads"},
		"an unknown kind":               {workloadFaultRule(func(s *v1.FaultRuleSpec) { s.Workloads = &v1.RuleWorkloads{Kinds: []string{"Nope"}} }), "is not a workload kind"},
		"an unknown scope": {workloadFaultRule(func(s *v1.FaultRuleSpec) {
			s.Workloads = &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{"Nope"}}
		}), "is not a scope"},
		"recoverAfter": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) { s.RecoverAfter = "soon" }), "spec.recoverAfter"},
		"a negative notification.after": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
			s.Notification = &v1.FaultNotification{After: negative}
		}), "notification.after"},
		"a channel that does not exist": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
			s.Notification = &v1.FaultNotification{Channels: []string{"gone"}}
		}), "gone"},
		"a selector that does not parse": {nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
			s.Clusters = v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Nope"}}}}
		}), "spec.clusters.selector"},
		"two overrides for a cluster":       {override(v1.FaultRuleOverride{Clusters: []string{"a"}}, v1.FaultRuleOverride{Clusters: []string{"b", "a"}}), "a is in overrides[0] already"},
		"two overrides for every cluster":   {override(v1.FaultRuleOverride{}, v1.FaultRuleOverride{}), "for every cluster already"},
		"recoverAfter of an override":       {override(v1.FaultRuleOverride{RecoverAfter: "-1m"}), "overrides[0].recoverAfter"},
		"an override's channel":             {override(v1.FaultRuleOverride{Channels: []string{"gone"}}), "gone"},
		"an override of no signal":          {source(v1.FaultSourceOverride{Name: "gone"}), "has no signal"},
		"an override's negative for":        {source(v1.FaultSourceOverride{Name: "metric", For: negative}), ".for"},
		"the threshold of a metric":         {source(v1.FaultSourceOverride{Name: "metric", Threshold: &two}), ".threshold"},
		"observing a signal with no action": {source(v1.FaultSourceOverride{Name: "check", Observe: &yes}), ".observe"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, tc.rule, nil))
			if tc.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
			} else {
				assertRefused(t, resp, tc.want)
			}
		})
	}
}

func TestFaultRuleValidatorKeepsNamesAndIDsApart(t *testing.T) {
	ctx := context.Background()
	taken := nodeFaultRule("node-not-ready", func(s *v1.FaultRuleSpec) { s.ID = "NotReady" })
	cli := alertClient(t, metricRule("an-alert", "up == 0"), taken)
	faults := &FaultRuleValidator{Client: cli, decoder: newDecoder(t)}
	alerts := &AlertRuleValidator{Client: cli, decoder: newDecoder(t)}

	assertRefused(t, faults.Handle(ctx, newRequest(t, admissionv1.Create, nodeFaultRule("an-alert", nil), nil)), "AlertRule an-alert has this name")
	assertRefused(t, alerts.Handle(ctx, newRequest(t, admissionv1.Create, metricRule("node-not-ready", "up == 0"), nil)), "FaultRule node-not-ready has this name")
	assertRefused(t, faults.Handle(ctx, newRequest(t, admissionv1.Create, nodeFaultRule("other", func(s *v1.FaultRuleSpec) { s.ID = "NotReady" }), nil)), "has the ID")
	assertRefused(t, faults.Handle(ctx, newRequest(t, admissionv1.Create, nodeFaultRule("notready", nil), nil)), "has the ID")
	assertRefused(t, faults.Handle(ctx, newRequest(t, admissionv1.Create, nodeFaultRule("501", nil), nil)), "a node check's ID")
	resp := faults.Handle(ctx, newRequest(t, admissionv1.Update, taken, taken))
	assert.Assert(t, resp.Allowed, "%v", resp.Result)

	assertRefused(t, (&FaultRuleValidator{Client: unreachableClient(t), decoder: newDecoder(t)}).
		Handle(ctx, newRequest(t, admissionv1.Create, nodeFaultRule("r", nil), nil)), "apiserver unavailable")
	assert.Assert(t, !faults.Handle(ctx, badRequest(admissionv1.Create)).Allowed)
	assert.Assert(t, faults.Handle(ctx, deleteRequest("node-not-ready")).Allowed)
}

// A channel or a template a FaultRule uses, also in an override only, cannot be deleted.
func TestWhatAFaultRuleUsesIsNotDeleted(t *testing.T) {
	ctx := context.Background()
	cli := alertClient(t, teamsChannel("ops", ""), teamsChannel("oncall", ""), teamsChannel("free", ""),
		nodeFaultRule("r", func(s *v1.FaultRuleSpec) {
			s.Notification = &v1.FaultNotification{Channels: []string{"ops"}, Template: "tmpl"}
			s.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c1"}, Channels: []string{"oncall"}}}
		}))
	channels := &NotificationChannelValidator{Client: cli, decoder: newDecoder(t)}
	assertRefused(t, channels.Handle(ctx, deleteRequest("ops")), "FaultRule")
	assertRefused(t, channels.Handle(ctx, deleteRequest("oncall")), "FaultRule")
	assert.Assert(t, channels.Handle(ctx, deleteRequest("free")).Allowed)
	assertRefused(t, (&NotificationTemplateValidator{Client: cli, decoder: newDecoder(t)}).Handle(ctx, deleteRequest("tmpl")), "FaultRule")
}

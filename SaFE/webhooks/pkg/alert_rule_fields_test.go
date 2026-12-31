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

func TestAlertRuleFields(t *testing.T) {
	metric := func(expr string, change func(*v1.AlertRuleSpec)) *v1.AlertRule {
		r := metricRule("r", expr)
		if change != nil {
			change(&r.Spec)
		}
		return r
	}
	outcome := func(window time.Duration, change func(*v1.AlertRuleSpec)) *v1.AlertRule {
		return metric("", func(s *v1.AlertRuleSpec) {
			s.Type, s.Metric = v1.AlertRuleOutcome, nil
			s.Outcome = &v1.OutcomeRule{Causes: []v1.OutcomeCause{v1.OutcomeStartFailed}, Window: metav1.Duration{Duration: window}, Threshold: 1}
			if change != nil {
				change(s)
			}
		})
	}
	train, three := &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.TrainScope}}, int32(3)
	overrides := func(o ...v1.AlertRuleOverride) func(*v1.AlertRuleSpec) {
		return func(s *v1.AlertRuleSpec) { s.Overrides = o }
	}
	log := logRule("r", v1.LogRule{Source: v1.LogRuleKernel, Pattern: "x"})
	limited := log.DeepCopy()
	limited.Spec.Workloads = train
	v := &AlertRuleValidator{Client: alertClient(t, teamsChannel("ops", "")), decoder: newDecoder(t)}
	for name, tc := range map[string]struct {
		rule *v1.AlertRule
		want string
	}{
		"types of workloads":           {metric("workload_x > 0", func(s *v1.AlertRuleSpec) { s.Workloads = train }), ""},
		"no series of workloads":       {metric("up == 0", func(s *v1.AlertRuleSpec) { s.Workloads = train }), "no workload_* series"},
		"an unknown kind":              {metric("workload_x > 0", func(s *v1.AlertRuleSpec) { s.Workloads = &v1.RuleWorkloads{Kinds: []string{"Nope"}} }), "is not a workload kind"},
		"a kernel log rule":            {log, ""},
		"a log rule of some workloads": {limited, "a log rule cannot be limited"},
		"a day":                        {metric("max_over_time(x[24h])", nil), ""},
		"seven days":                   {metric("max_over_time(x[7d])", nil), "back, its ranges"},
		"a subquery over a day":        {metric("max_over_time((sum(rate(x[1h])))[23h:1m] offset 1h)", nil), "back, its ranges"},
		"outcome":                      {outcome(10*time.Minute, overrides(v1.AlertRuleOverride{Threshold: &three})), ""},
		"outcome over two days":        {outcome(48*time.Hour, nil), "spec.outcome.window"},
		"an override": {metric("up == 0", overrides(v1.AlertRuleOverride{Channels: []string{"ops"}},
			v1.AlertRuleOverride{Clusters: []string{"c1"}, For: &metav1.Duration{Duration: time.Hour}})), ""},
		"two overrides for a cluster": {metric("up == 0", overrides(v1.AlertRuleOverride{Clusters: []string{"c1"}}, v1.AlertRuleOverride{Clusters: []string{"c1"}})), "already"},
		"the threshold of a metric":   {metric("up == 0", overrides(v1.AlertRuleOverride{Threshold: &three})), ".threshold"},
		"the for of an outcome":       {outcome(time.Minute, overrides(v1.AlertRuleOverride{For: &metav1.Duration{}})), ".for"},
		"an override's channel":       {metric("up == 0", overrides(v1.AlertRuleOverride{Channels: []string{"gone"}})), "gone"},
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

	// A channel only an override names cannot be deleted either.
	r := metric("up == 0", overrides(v1.AlertRuleOverride{Channels: []string{"ops"}}))
	channels := &NotificationChannelValidator{Client: alertClient(t, r, teamsChannel("ops", "")), decoder: newDecoder(t)}
	assertRefused(t, channels.Handle(context.Background(), deleteRequest("ops")), "AlertRule")
}

// The result of a fault rule's expression has to say which node, or workload, it is about.
func TestFaultRuleExpressionsNameTheSubject(t *testing.T) {
	v := &FaultRuleValidator{Client: alertClient(t), decoder: newDecoder(t)}
	for expr, want := range map[string]string{"max by (node) (x) > 0": "", "max by (pod) (x) > 0": "no node label", "max_over_time(x[25h])": "back, its ranges"} {
		rule := nodeFaultRule("r", func(s *v1.FaultRuleSpec) { s.Sources[0].Metric.Expr = expr })
		resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, rule, nil))
		if want == "" {
			assert.Assert(t, resp.Allowed, "%v", resp.Result)
		} else {
			assertRefused(t, resp, want)
		}
	}
}

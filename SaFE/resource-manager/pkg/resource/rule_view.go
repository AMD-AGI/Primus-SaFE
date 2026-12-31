/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/promql"
)

// clusterRule is a rule the AlertRuleController renders into data-plane clusters: an AlertRule or a FaultRule. The two
// kinds cannot have the same name, since what they render is named after them.
type clusterRule interface {
	object() client.Object
	copy() clusterRule
	finalizer() string
	// list returns the names of every rule of the kind.
	list(ctx context.Context, c client.Reader) ([]string, error)
	// selector picks the clusters, nil when the rule is rendered nowhere.
	selector() *v1.SuiteClusterSelector
	// runsOn reports whether the rule is rendered on a selected cluster.
	runsOn(cluster string) bool
	clusters() *[]v1.AlertRuleClusterStatus
	status() any
	// observe records in the status that it is of the current generation.
	observe()
	// syncTo writes the rule into a data plane as it is on that cluster.
	syncTo(ctx context.Context, d dataPlane, cluster string) error
	// metrics are the names of the metrics it reads.
	metrics() []string
}

type alertRuleView struct{ rule *v1.AlertRule }

func newAlertRuleView() clusterRule { return alertRuleView{&v1.AlertRule{}} }

func (v alertRuleView) object() client.Object                  { return v.rule }
func (v alertRuleView) copy() clusterRule                      { return alertRuleView{v.rule.DeepCopy()} }
func (v alertRuleView) finalizer() string                      { return v1.AlertRuleFinalizer }
func (v alertRuleView) runsOn(cluster string) bool             { return !v.rule.SpecFor(cluster).Disabled }
func (v alertRuleView) clusters() *[]v1.AlertRuleClusterStatus { return &v.rule.Status.Clusters }
func (v alertRuleView) status() any                            { return v.rule.Status }
func (v alertRuleView) observe()                               { v.rule.Status.ObservedGeneration = v.rule.Generation }

func (v alertRuleView) list(ctx context.Context, c client.Reader) ([]string, error) {
	rules := &v1.AlertRuleList{}
	if err := c.List(ctx, rules); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rules.Items))
	for i := range rules.Items {
		names = append(names, rules.Items[i].Name)
	}
	return names, nil
}

// selector is nil for an outcome rule, which the job-manager evaluates. A disabled rule is not left out here, since an
// override may enable it on a cluster.
func (v alertRuleView) selector() *v1.SuiteClusterSelector {
	if v.rule.Spec.Type == v1.AlertRuleOutcome {
		return nil
	}
	return &v.rule.Spec.Clusters
}

func (v alertRuleView) syncTo(ctx context.Context, d dataPlane, cluster string) error {
	rule := v.rule.DeepCopy()
	rule.Spec = *v.rule.SpecFor(cluster)
	if m := rule.Spec.Metric; m != nil {
		if kinds := commonfaults.KindsOf(rule.Spec.Workloads); kinds != nil {
			expr, _, err := promql.LimitToKinds(m.Expr, kinds)
			if err != nil {
				return fmt.Errorf("limit the expression to the workloads: %w", err)
			}
			m.Expr = expr
		}
	}
	return d.sync(ctx, rule, cluster)
}

func (v alertRuleView) metrics() []string {
	if v.rule.Spec.Metric == nil {
		return nil
	}
	names, _ := promql.Metrics(v.rule.Spec.Metric.Expr)
	return names
}

type faultRuleView struct{ rule *v1.FaultRule }

func newFaultRuleView() clusterRule { return faultRuleView{&v1.FaultRule{}} }

func (v faultRuleView) object() client.Object                  { return v.rule }
func (v faultRuleView) copy() clusterRule                      { return faultRuleView{v.rule.DeepCopy()} }
func (v faultRuleView) finalizer() string                      { return v1.FaultRuleFinalizer }
func (v faultRuleView) runsOn(cluster string) bool             { return !v.rule.SpecFor(cluster).Disabled }
func (v faultRuleView) clusters() *[]v1.AlertRuleClusterStatus { return &v.rule.Status.Clusters }
func (v faultRuleView) status() any                            { return v.rule.Status }
func (v faultRuleView) observe()                               { v.rule.Status.ObservedGeneration = v.rule.Generation }

func (v faultRuleView) list(ctx context.Context, c client.Reader) ([]string, error) {
	rules := &v1.FaultRuleList{}
	if err := c.List(ctx, rules); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rules.Items))
	for i := range rules.Items {
		names = append(names, rules.Items[i].Name)
	}
	return names, nil
}

// selector is nil for a rule whose signals are all judged in the management plane. A disabled rule is not left out
// here, since an override may enable it on a cluster.
func (v faultRuleView) selector() *v1.SuiteClusterSelector {
	if !v.rule.Spec.HasRendered() {
		return nil
	}
	return &v.rule.Spec.Clusters
}

// syncTo writes the metric signals as one VMRule, an alert each, and the log signal as the rule's key of the log rules
// ConfigMap, and removes the one the rule has none of. Every alert names its signal in v1.FaultSourceLabel.
func (v faultRuleView) syncTo(ctx context.Context, d dataPlane, cluster string) error {
	name, spec := v.rule.Name, v.rule.SpecFor(cluster)
	var metrics []any
	var log *v1.FaultSource
	for i := range spec.Sources {
		switch s := &spec.Sources[i]; {
		case s.Metric != nil:
			metrics = append(metrics, faultMetricRule(name, spec, s, cluster))
		case s.Log != nil:
			log = s
		}
	}
	if len(metrics) > 0 {
		if err := d.applyVMRuleObject(ctx, vmRuleOf(name, metrics)); err != nil {
			return fmt.Errorf("apply VMRule: %w", err)
		}
	} else if err := d.deleteVMRule(ctx, name); err != nil {
		return fmt.Errorf("delete VMRule: %w", err)
	}
	if log == nil {
		if err := d.removeLogRule(ctx, name); err != nil {
			return fmt.Errorf("remove the log rule: %w", err)
		}
		return nil
	}
	value, err := json.Marshal(v1.RenderedLogRule{Name: name, Severity: spec.Severity, LogRule: *log.Log,
		Labels: faultSignalLabels(name, spec, log.Name, cluster)})
	if err != nil {
		return err
	}
	if err := d.applyLogRuleValue(ctx, name, string(value)); err != nil {
		return fmt.Errorf("apply the log rule: %w", err)
	}
	return nil
}

func (v faultRuleView) metrics() []string {
	var out []string
	for _, s := range v.rule.Spec.Sources {
		if s.Metric != nil {
			names, _ := promql.Metrics(s.Metric.Expr)
			out = append(out, names...)
		}
	}
	return out
}

// faultMetricRule is the vmalert rule of a metric signal.
func faultMetricRule(name string, spec *v1.FaultRuleSpec, s *v1.FaultSource, cluster string) map[string]any {
	r := map[string]any{"alert": name, "expr": s.Metric.Expr, "labels": stringMapAny(faultSignalLabels(name, spec, s.Name, cluster))}
	if d := s.Metric.For; d != nil && d.Duration > 0 {
		r["for"] = ruleDuration(d.Duration)
	}
	if d := s.Metric.KeepFiringFor; d != nil && d.Duration > 0 {
		r["keep_firing_for"] = ruleDuration(d.Duration)
	}
	return r
}

func faultSignalLabels(name string, spec *v1.FaultRuleSpec, source, cluster string) map[string]string {
	return map[string]string{"cluster": cluster, "rule": name, "severity": string(spec.Severity), v1.FaultSourceLabel: source}
}

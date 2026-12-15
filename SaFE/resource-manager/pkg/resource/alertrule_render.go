/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// vmRuleGVR is the VictoriaMetrics operator's VMRule, which vmalert on the data plane runs.
var vmRuleGVR = schema.GroupVersionResource{Group: "operator.victoriametrics.com", Version: "v1beta1", Resource: "vmrules"}

// alertRuleFieldManager owns the VMRules; a log rule's key of the ConfigMap is owned by a manager of its own (logRuleFieldManager),
// so the rules applied at once each set their own key and none removes another's.
const alertRuleFieldManager = v1.AlertControllerName

func logRuleFieldManager(rule string) string { return v1.AlertControllerName + "/" + rule }

// reservedRuleLabels are the labels the platform sets on every alert of a rule; the webhook refuses them in a rule.
var reservedRuleLabels = []string{"alertname", "cluster", "rule", "severity"}

// dataPlane is what the controller writes through on a data-plane cluster.
type dataPlane struct {
	kube    kubernetes.Interface
	dynamic dynamic.Interface
}

// ruleLabels are the labels of every alert of rule on cluster: its own, and the cluster, the rule and the severity.
func ruleLabels(rule *v1.AlertRule, cluster string) map[string]string {
	out := map[string]string{}
	for k, v := range rule.Spec.Labels {
		if !slices.Contains(reservedRuleLabels, k) {
			out[k] = v
		}
	}
	out["cluster"], out["rule"], out["severity"] = cluster, rule.Name, string(rule.Spec.Severity)
	return out
}

func stringMapAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// vmRule is the VMRule a metric rule renders into on cluster: one group of one rule, both named after it.
func vmRule(rule *v1.AlertRule, cluster string) *unstructured.Unstructured {
	m := rule.Spec.Metric
	r := map[string]any{"alert": rule.Name, "expr": m.Expr, "labels": stringMapAny(ruleLabels(rule, cluster))}
	if m.For != nil && m.For.Duration > 0 {
		r["for"] = m.For.Duration.String()
	}
	if m.KeepFiringFor != nil && m.KeepFiringFor.Duration > 0 {
		r["keep_firing_for"] = m.KeepFiringFor.Duration.String()
	}
	if len(rule.Spec.Annotations) > 0 {
		r["annotations"] = stringMapAny(rule.Spec.Annotations)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": vmRuleGVR.GroupVersion().String(),
		"kind":       "VMRule",
		"metadata": map[string]any{
			"name":      v1.AlertRuleVMRulePrefix + rule.Name,
			"namespace": v1.AlertNamespace,
			"labels":    map[string]any{v1.AlertManagedByLabel: v1.AlertControllerName, v1.AlertRuleLabel: rule.Name},
		},
		"spec": map[string]any{"groups": []any{map[string]any{"name": rule.Name, "rules": []any{r}}}},
	}}
	return obj
}

// renderedLogRule is the value of a log rule's key in the log rules ConfigMap of cluster.
func renderedLogRule(rule *v1.AlertRule, cluster string) (string, error) {
	b, err := json.Marshal(v1.RenderedLogRule{
		Name:        rule.Name,
		Severity:    rule.Spec.Severity,
		LogRule:     *rule.Spec.Log,
		Labels:      ruleLabels(rule, cluster),
		Annotations: rule.Spec.Annotations,
	})
	return string(b), err
}

func (d dataPlane) applyVMRule(ctx context.Context, rule *v1.AlertRule, cluster string) error {
	if d.dynamic == nil {
		return fmt.Errorf("no dynamic client for the cluster")
	}
	obj := vmRule(rule, cluster)
	_, err := d.dynamic.Resource(vmRuleGVR).Namespace(v1.AlertNamespace).Apply(ctx, obj.GetName(), obj,
		metav1.ApplyOptions{FieldManager: alertRuleFieldManager, Force: true})
	return err
}

func (d dataPlane) deleteVMRule(ctx context.Context, rule string) error {
	if d.dynamic == nil {
		return fmt.Errorf("no dynamic client for the cluster")
	}
	err := d.dynamic.Resource(vmRuleGVR).Namespace(v1.AlertNamespace).Delete(ctx, v1.AlertRuleVMRulePrefix+rule, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (d dataPlane) applyLogRule(ctx context.Context, rule *v1.AlertRule, cluster string) error {
	value, err := renderedLogRule(rule, cluster)
	if err != nil {
		return err
	}
	cm := applycorev1.ConfigMap(v1.LogRulesConfigMap, v1.AlertNamespace).
		WithLabels(map[string]string{v1.AlertManagedByLabel: v1.AlertControllerName}).
		WithData(map[string]string{rule.Name: value})
	_, err = d.kube.CoreV1().ConfigMaps(v1.AlertNamespace).Apply(ctx, cm,
		metav1.ApplyOptions{FieldManager: logRuleFieldManager(rule.Name), Force: true})
	return err
}

// removeLogRule removes a rule's key from the log rules ConfigMap, whoever wrote it.
func (d dataPlane) removeLogRule(ctx context.Context, rule string) error {
	cm, err := d.kube.CoreV1().ConfigMaps(v1.AlertNamespace).Get(ctx, v1.LogRulesConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := cm.Data[rule]; !ok {
		return nil
	}
	patch, _ := json.Marshal(map[string]any{"data": map[string]any{rule: nil}})
	_, err = d.kube.CoreV1().ConfigMaps(v1.AlertNamespace).Patch(ctx, v1.LogRulesConfigMap, types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: logRuleFieldManager(rule)})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// sync writes rule into the data plane: a metric rule as its VMRule, a log rule as its key of the ConfigMap, and
// removes what a rule of the other type left there.
func (d dataPlane) sync(ctx context.Context, rule *v1.AlertRule, cluster string) error {
	if rule.Spec.Type == v1.AlertRuleMetric && rule.Spec.Metric != nil {
		if err := d.applyVMRule(ctx, rule, cluster); err != nil {
			return fmt.Errorf("apply VMRule: %w", err)
		}
		if err := d.removeLogRule(ctx, rule.Name); err != nil {
			return fmt.Errorf("remove the log rule: %w", err)
		}
		return nil
	}
	if rule.Spec.Type == v1.AlertRuleLog && rule.Spec.Log != nil {
		if err := d.applyLogRule(ctx, rule, cluster); err != nil {
			return fmt.Errorf("apply the log rule: %w", err)
		}
		if err := d.deleteVMRule(ctx, rule.Name); err != nil {
			return fmt.Errorf("delete VMRule: %w", err)
		}
		return nil
	}
	return fmt.Errorf("a %s rule without its %s block", rule.Spec.Type, rule.Spec.Type)
}

// remove deletes what rule rendered into the data plane.
func (d dataPlane) remove(ctx context.Context, rule string) error {
	if err := d.deleteVMRule(ctx, rule); err != nil {
		return fmt.Errorf("delete VMRule: %w", err)
	}
	if err := d.removeLogRule(ctx, rule); err != nil {
		return fmt.Errorf("remove the log rule: %w", err)
	}
	return nil
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func newFaultRuleTest(t *testing.T, objs ...client.Object) *alertRuleTest {
	at := newAlertRuleTest(t)
	at.r.view = newFaultRuleView
	at.r.Client = ctrlfake.NewClientBuilder().WithScheme(at.r.Scheme()).WithStatusSubresource(&v1.FaultRule{}).WithObjects(objs...).Build()
	return at
}

func (at *alertRuleTest) faultRule(name string) *v1.FaultRule {
	at.t.Helper()
	rule := &v1.FaultRule{}
	require.NoError(at.t, at.r.Get(context.Background(), types.NamespacedName{Name: name}, rule))
	return rule
}

func (at *alertRuleTest) updateFaultRule(name string, change func(*v1.FaultRule)) {
	at.t.Helper()
	rule := at.faultRule(name)
	change(rule)
	rule.Generation++
	require.NoError(at.t, at.r.Update(context.Background(), rule))
	at.reconcile(name)
}

func memoryFaultRule(clusters ...string) *v1.FaultRule {
	return &v1.FaultRule{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-memory-error", Generation: 1},
		Spec: v1.FaultRuleSpec{
			Severity: v1.AlertSeverityWarning,
			Clusters: v1.SuiteClusterSelector{Names: clusters},
			Subject:  v1.FaultRuleSubject{Kind: v1.FaultSubjectNode},
			Sources: []v1.FaultSource{
				{Name: "deferred", Metric: &v1.MetricRule{Expr: "deferred > 0", For: &metav1.Duration{Duration: time.Minute}}},
				{Name: "consumed", Action: v1.FaultActionIsolate, Observe: true, Log: &v1.LogRule{Source: v1.LogRuleEvent, Pattern: "poison",
					PatternType: v1.LogPatternContains, TargetField: "reason", Threshold: 1, Window: metav1.Duration{Duration: 5 * time.Minute}}},
				{Name: "repeated", Metric: &v1.MetricRule{Expr: "repeated > 1", KeepFiringFor: &metav1.Duration{Duration: time.Hour}}},
				{Name: "check", NodeCondition: &v1.NodeConditionSource{Check: "009"}},
			},
		},
	}
}

// The metric signals become one VMRule with an alert each and the log signal the rule's key, all naming their signal;
// a node condition is not judged on the data plane.
func TestFaultRuleRendersItsMetricAndLogSignals(t *testing.T) {
	at := newFaultRuleTest(t, suiteCluster("c1"), memoryFaultRule("c1", "gone"))
	at.reconcile("gpu-memory-error")

	obj := at.vmRule("c1", "gpu-memory-error")
	require.NotNil(t, obj)
	groups, _, err := unstructured.NestedSlice(obj.Object, "spec", "groups")
	require.NoError(t, err)
	require.Len(t, groups, 1)
	labels := func(source string) map[string]any {
		return map[string]any{"cluster": "c1", "rule": "gpu-memory-error", "severity": "warning", v1.FaultSourceLabel: source}
	}
	assert.Equal(t, []any{
		map[string]any{"alert": "gpu-memory-error", "expr": "deferred > 0", "for": "1m", "labels": labels("deferred")},
		map[string]any{"alert": "gpu-memory-error", "expr": "repeated > 1", "keep_firing_for": "1h", "labels": labels("repeated")},
	}, groups[0].(map[string]any)["rules"])

	var log v1.RenderedLogRule
	require.NoError(t, json.Unmarshal([]byte(at.logRules("c1")["gpu-memory-error"]), &log))
	assert.Equal(t, "consumed", log.Labels[v1.FaultSourceLabel])
	assert.Equal(t, "poison", log.Pattern)

	rule := at.faultRule("gpu-memory-error")
	assert.Equal(t, []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true, Written: true}, {Name: "gone", Message: "the cluster does not exist"}}, rule.Status.Clusters)
	assert.Equal(t, int64(1), rule.Status.ObservedGeneration)
	assert.Contains(t, rule.Finalizers, v1.FaultRuleFinalizer)
	assert.Len(t, at.r.allRules(context.Background(), nil), 1)
}

// An override changes the rule on its cluster only, and one that disables it there removes it from there.
func TestFaultRuleOverridesAreRenderedPerCluster(t *testing.T) {
	at := newFaultRuleTest(t, suiteCluster("c1"), suiteCluster("c2"), memoryFaultRule("c1", "c2"))
	at.reconcile("gpu-memory-error")
	three := int32(3)
	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) {
		r.Spec.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c2"}, Sources: []v1.FaultSourceOverride{{Name: "consumed", Threshold: &three}}}}
	})
	for cluster, want := range map[string]int32{"c1": 1, "c2": 3} {
		var log v1.RenderedLogRule
		require.NoError(t, json.Unmarshal([]byte(at.logRules(cluster)["gpu-memory-error"]), &log))
		assert.Equal(t, want, log.Threshold, cluster)
	}

	yes, no := true, false
	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) {
		r.Spec.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c2"}, Disabled: &yes}}
	})
	assert.NotNil(t, at.vmRule("c1", "gpu-memory-error"))
	assert.Nil(t, at.vmRule("c2", "gpu-memory-error"))
	assert.Empty(t, at.logRules("c2")["gpu-memory-error"])

	// Disabled in general and enabled on one cluster.
	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) {
		r.Spec.Disabled = true
		r.Spec.Overrides = []v1.FaultRuleOverride{{Clusters: []string{"c2"}, Disabled: &no}}
	})
	assert.Nil(t, at.vmRule("c1", "gpu-memory-error"))
	assert.NotNil(t, at.vmRule("c2", "gpu-memory-error"))
}

// A rule that loses its metric and log signals, and a deleted one, leave nothing on the data plane.
func TestFaultRuleRemovesWhatItNoLongerHas(t *testing.T) {
	at := newFaultRuleTest(t, suiteCluster("c1"), memoryFaultRule("c1"))
	at.reconcile("gpu-memory-error")
	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) { r.Spec.Sources = r.Spec.Sources[:1] })
	assert.NotNil(t, at.vmRule("c1", "gpu-memory-error"))
	assert.Empty(t, at.logRules("c1")["gpu-memory-error"])

	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) {
		r.Spec.Sources = []v1.FaultSource{{Name: "check", NodeCondition: &v1.NodeConditionSource{Check: "009"}}}
	})
	assert.Nil(t, at.vmRule("c1", "gpu-memory-error"))
	assert.Empty(t, at.faultRule("gpu-memory-error").Status.Clusters)

	at.updateFaultRule("gpu-memory-error", func(r *v1.FaultRule) { r.Spec = memoryFaultRule("c1").Spec })
	require.NotNil(t, at.vmRule("c1", "gpu-memory-error"))
	require.NoError(t, at.r.Delete(context.Background(), at.faultRule("gpu-memory-error")))
	at.reconcile("gpu-memory-error")
	assert.Nil(t, at.vmRule("c1", "gpu-memory-error"))
	assert.Empty(t, at.logRules("c1")["gpu-memory-error"])
	assert.Error(t, at.r.Get(context.Background(), types.NamespacedName{Name: "gpu-memory-error"}, &v1.FaultRule{}))
}

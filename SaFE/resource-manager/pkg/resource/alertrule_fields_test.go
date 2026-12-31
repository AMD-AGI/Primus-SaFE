/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func (at *alertRuleTest) renderedRule(cluster, name string) map[string]any {
	at.t.Helper()
	obj := at.vmRule(cluster, name)
	require.NotNil(at.t, obj)
	groups, _, _ := unstructured.NestedSlice(obj.Object, "spec", "groups")
	return groups[0].(map[string]any)["rules"].([]any)[0].(map[string]any)
}

// The types of workloads go into the expression, and an override changes the rule on its cluster only.
func TestAlertRuleWorkloadsAndOverrides(t *testing.T) {
	r := metricRule("train-gpu-stalled", "c1", "c2")
	r.Spec.Metric.Expr = `max by (workload_id) (workload_gpu_utilization) < 1`
	r.Spec.Workloads = &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.RayScope}, Kinds: []string{"Job"}}
	r.Spec.Overrides = []v1.AlertRuleOverride{{Clusters: []string{"c2"}, Severity: v1.AlertSeverityWarning, For: &metav1.Duration{Duration: 2 * time.Hour}}}
	at := newAlertRuleTest(t, suiteCluster("c1"), suiteCluster("c2"), r)
	at.reconcile("train-gpu-stalled")
	c1, c2 := at.renderedRule("c1", "train-gpu-stalled"), at.renderedRule("c2", "train-gpu-stalled")
	assert.Equal(t, `max(workload_gpu_utilization{workload_type=~"Job|RayJob"}) by(workload_id) < 1`, c1["expr"])
	assert.Equal(t, []any{"1m", "critical"}, []any{c1["for"], c1["labels"].(map[string]any)["severity"]})
	assert.Equal(t, []any{"2h", "warning"}, []any{c2["for"], c2["labels"].(map[string]any)["severity"]})

	at.update("train-gpu-stalled", func(r *v1.AlertRule) { r.Spec.Overrides[0].Disabled = ptr.To(true) })
	at.reconcile("train-gpu-stalled")
	assert.NotNil(t, at.vmRule("c1", "train-gpu-stalled"))
	assert.Nil(t, at.vmRule("c2", "train-gpu-stalled"))
}

// An outcome rule is not rendered: the job-manager evaluates it.
func TestAnOutcomeRuleIsNotRendered(t *testing.T) {
	r := metricRule("ci-runner-start-failures", "c1")
	r.Spec.Type, r.Spec.Metric = v1.AlertRuleOutcome, nil
	r.Spec.Outcome = &v1.OutcomeRule{Causes: []v1.OutcomeCause{v1.OutcomeStartFailed}, Window: metav1.Duration{Duration: time.Minute}, Threshold: 1}
	at := newAlertRuleTest(t, suiteCluster("c1"), r)
	at.reconcile("ci-runner-start-failures")
	assert.Nil(t, at.vmRule("c1", "ci-runner-start-failures"))
	assert.Empty(t, at.rule("ci-runner-start-failures").Status.Clusters)
}

// Whether a cluster has data for a rule is asked as the rule is written, and not known while the store does not answer.
func TestWhetherAClusterHasData(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), metricRule("m", "c1"), logRule("l", "c1"))
	var asked []string
	has, failure := false, error(nil)
	at.r.hasMetric = func(_ context.Context, _ dataPlane, names []string) (bool, error) {
		asked = names
		return has, failure
	}
	now := time.Now()
	at.r.now = func() time.Time { return now }
	status := func(name string) *bool {
		at.reconcile(name)
		return at.rule(name).Status.Clusters[0].HasData
	}
	assert.Equal(t, ptr.To(false), status("m"))
	assert.Equal(t, []string{"kernel_error_events_total"}, asked)
	has = true
	assert.Equal(t, ptr.To(false), status("m"), "asked again with the next write")
	now = now.Add(alertRuleResync + time.Second)
	assert.Equal(t, ptr.To(true), status("m"))
	failure, now = errors.New("no answer"), now.Add(alertRuleResync+time.Second)
	assert.Nil(t, status("m"))
	assert.Nil(t, status("l"))
}

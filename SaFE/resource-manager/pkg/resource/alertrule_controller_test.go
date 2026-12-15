/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// newFakeDynamic is a dynamic client whose server-side apply replaces the object, as every apply of the controller
// carries the whole VMRule.
func newFakeDynamic() *dynamicfake.FakeDynamicClient {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{vmRuleGVR: "VMRuleList"})
	dyn.PrependReactor("patch", "vmrules", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		if patch.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(patch.GetPatch(), &obj.Object); err != nil {
			return true, nil, err
		}
		if _, err := dyn.Tracker().Get(vmRuleGVR, obj.GetNamespace(), obj.GetName()); apierrors.IsNotFound(err) {
			return true, obj, dyn.Tracker().Create(vmRuleGVR, obj, obj.GetNamespace())
		}
		return true, obj, dyn.Tracker().Update(vmRuleGVR, obj, obj.GetNamespace())
	})
	return dyn
}

type fakeDataPlane struct {
	kube *kubefake.Clientset
	dyn  *dynamicfake.FakeDynamicClient
}

type alertRuleTest struct {
	t       *testing.T
	r       *AlertRuleController
	planes  map[string]*fakeDataPlane
	refused map[string]error
}

func newAlertRuleTest(t *testing.T, objs ...client.Object) *alertRuleTest {
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.AlertRule{}).WithObjects(objs...).Build()
	at := &alertRuleTest{t: t, planes: map[string]*fakeDataPlane{}, refused: map[string]error{}}
	at.r = &AlertRuleController{Client: cl, clients: func(cluster string) (dataPlane, error) {
		if err := at.refused[cluster]; err != nil {
			return dataPlane{}, err
		}
		p := at.plane(cluster)
		return dataPlane{kube: p.kube, dynamic: p.dyn}, nil
	}}
	return at
}

func (at *alertRuleTest) plane(cluster string) *fakeDataPlane {
	if at.planes[cluster] == nil {
		at.planes[cluster] = &fakeDataPlane{kube: kubefake.NewClientset(), dyn: newFakeDynamic()}
	}
	return at.planes[cluster]
}

func (at *alertRuleTest) reconcile(name string) ctrlruntime.Result {
	at.t.Helper()
	res, err := at.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: name}})
	require.NoError(at.t, err)
	return res
}

func (at *alertRuleTest) rule(name string) *v1.AlertRule {
	at.t.Helper()
	rule := &v1.AlertRule{}
	require.NoError(at.t, at.r.Get(context.Background(), types.NamespacedName{Name: name}, rule))
	return rule
}

func (at *alertRuleTest) update(name string, change func(*v1.AlertRule)) {
	at.t.Helper()
	rule := at.rule(name)
	change(rule)
	require.NoError(at.t, at.r.Update(context.Background(), rule))
}

func (at *alertRuleTest) vmRule(cluster, rule string) *unstructured.Unstructured {
	obj, err := at.plane(cluster).dyn.Resource(vmRuleGVR).Namespace(v1.AlertNamespace).
		Get(context.Background(), v1.AlertRuleVMRulePrefix+rule, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(at.t, err)
	return obj
}

func (at *alertRuleTest) logRules(cluster string) map[string]string {
	cm, err := at.plane(cluster).kube.CoreV1().ConfigMaps(v1.AlertNamespace).Get(context.Background(), v1.LogRulesConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(at.t, err)
	return cm.Data
}

func metricRule(name string, clusters ...string) *v1.AlertRule {
	return &v1.AlertRule{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: v1.AlertRuleSpec{
			Type:     v1.AlertRuleMetric,
			Clusters: v1.SuiteClusterSelector{Names: clusters},
			Severity: v1.AlertSeverityCritical,
			Metric: &v1.MetricRule{Expr: `increase(kernel_error_events_total{error_type="gpu_hang"}[5m]) > 0`,
				For: &metav1.Duration{Duration: time.Minute}, KeepFiringFor: &metav1.Duration{Duration: 5 * time.Minute}},
			Labels:      map[string]string{"team": "infra", "cluster": "spoofed"},
			Annotations: map[string]string{"summary": "GPU hang on {{ $labels.node }}"},
		},
	}
}

func logRule(name string, clusters ...string) *v1.AlertRule {
	return &v1.AlertRule{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: v1.AlertRuleSpec{
			Type:     v1.AlertRuleLog,
			Clusters: v1.SuiteClusterSelector{Names: clusters},
			Severity: v1.AlertSeverityWarning,
			Log: &v1.LogRule{Source: v1.LogRuleEvent, Pattern: "OOMKilled", PatternType: v1.LogPatternContains, TargetField: "reason",
				Threshold: 1, Window: metav1.Duration{Duration: 5 * time.Minute}},
		},
	}
}

// A metric rule becomes a VMRule on each cluster it names, with the platform's labels; a cluster that does not
// exist is reported.
func TestAlertRuleRendersAMetricRule(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), metricRule("gpu-hang", "c1", "gone"))
	res := at.reconcile("gpu-hang")
	assert.Equal(t, alertRuleRetry, res.RequeueAfter)

	rule := at.rule("gpu-hang")
	assert.Contains(t, rule.Finalizers, v1.AlertRuleFinalizer)
	assert.Equal(t, int64(1), rule.Status.ObservedGeneration)
	assert.Equal(t, []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true}, {Name: "gone", Message: "the cluster does not exist"}},
		rule.Status.Clusters)

	obj := at.vmRule("c1", "gpu-hang")
	require.NotNil(t, obj)
	assert.Equal(t, map[string]string{v1.AlertManagedByLabel: v1.AlertControllerName, v1.AlertRuleLabel: "gpu-hang"}, obj.GetLabels())
	groups, _, _ := unstructured.NestedSlice(obj.Object, "spec", "groups")
	require.Len(t, groups, 1)
	group := groups[0].(map[string]any)
	assert.Equal(t, "gpu-hang", group["name"])
	assert.Equal(t, []any{map[string]any{
		"alert": "gpu-hang", "expr": `increase(kernel_error_events_total{error_type="gpu_hang"}[5m]) > 0`,
		"for": "1m0s", "keep_firing_for": "5m0s",
		"labels":      map[string]any{"team": "infra", "cluster": "c1", "rule": "gpu-hang", "severity": "critical"},
		"annotations": map[string]any{"summary": "GPU hang on {{ $labels.node }}"},
	}}, group["rules"])
	assert.Nil(t, at.logRules("c1"))

	// Everything synced: written again only after the resync.
	at.update("gpu-hang", func(r *v1.AlertRule) { r.Spec.Clusters.Names = []string{"c1"} })
	assert.Equal(t, alertRuleResync, at.reconcile("gpu-hang").RequeueAfter)
}

// Each log rule has its key of the ConfigMap; a disabled rule's key is removed, the others' stay.
func TestAlertRuleRendersLogRulesIntoOneConfigMap(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), logRule("oom", "c1"), logRule("evicted", "c1"))
	at.reconcile("oom")
	at.reconcile("evicted")
	data := at.logRules("c1")
	require.Len(t, data, 2)
	var got v1.RenderedLogRule
	require.NoError(t, json.Unmarshal([]byte(data["oom"]), &got))
	assert.Equal(t, v1.RenderedLogRule{Name: "oom", Severity: v1.AlertSeverityWarning, LogRule: *logRule("oom").Spec.Log,
		Labels: map[string]string{"cluster": "c1", "rule": "oom", "severity": "warning"}}, got)
	assert.Nil(t, at.vmRule("c1", "oom"))

	at.update("oom", func(r *v1.AlertRule) { r.Spec.Disabled = true })
	at.reconcile("oom")
	assert.Equal(t, []string{"evicted"}, keysOf(at.logRules("c1")))
	assert.Empty(t, at.rule("oom").Status.Clusters)
}

func keysOf(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A rule changed from metric to log leaves no VMRule behind, and back.
func TestAlertRuleChangingTypeRemovesTheOtherRendering(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), metricRule("r", "c1"))
	at.reconcile("r")
	require.NotNil(t, at.vmRule("c1", "r"))
	at.update("r", func(rule *v1.AlertRule) {
		rule.Spec.Type, rule.Spec.Metric, rule.Spec.Log = v1.AlertRuleLog, nil, logRule("r").Spec.Log
	})
	at.reconcile("r")
	assert.Nil(t, at.vmRule("c1", "r"))
	assert.Contains(t, at.logRules("c1"), "r")
	at.update("r", func(rule *v1.AlertRule) {
		rule.Spec.Type, rule.Spec.Metric, rule.Spec.Log = v1.AlertRuleMetric, metricRule("r").Spec.Metric, nil
	})
	at.reconcile("r")
	assert.NotNil(t, at.vmRule("c1", "r"))
	assert.NotContains(t, at.logRules("c1"), "r")
}

// A selector picks the clusters by label; one it no longer picks has the rule removed.
func TestAlertRuleFollowsTheSelector(t *testing.T) {
	c1, c2 := suiteCluster("c1"), suiteCluster("c2")
	rule := metricRule("r")
	rule.Spec.Clusters = v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"dataplane": "true"}}}
	at := newAlertRuleTest(t, c1, c2, rule)
	at.reconcile("r")
	assert.NotNil(t, at.vmRule("c1", "r"))
	assert.NotNil(t, at.vmRule("c2", "r"))

	c2 = &v1.Cluster{}
	require.NoError(t, at.r.Get(context.Background(), types.NamespacedName{Name: "c2"}, c2))
	c2.Labels = nil
	require.NoError(t, at.r.Update(context.Background(), c2))
	at.reconcile("r")
	assert.Nil(t, at.vmRule("c2", "r"))
	assert.Equal(t, []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true}}, at.rule("r").Status.Clusters)
	assert.Len(t, at.r.allRules(context.Background(), c2), 1)
}

// A cluster the controller cannot reach is reported, retried, and, once not selected, kept in the status until the
// rule can be removed from it.
func TestAlertRuleUnreachableClusters(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), suiteCluster("c2"), metricRule("r", "c1", "c2"))
	at.refused["c2"] = errors.New("the client for cluster c2 is not found")
	assert.Equal(t, alertRuleRetry, at.reconcile("r").RequeueAfter)
	assert.Equal(t, []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true},
		{Name: "c2", Message: "the client for cluster c2 is not found"}}, at.rule("r").Status.Clusters)

	at.update("r", func(rule *v1.AlertRule) { rule.Spec.Clusters.Names = []string{"c1"} })
	at.reconcile("r")
	status := at.rule("r").Status.Clusters
	require.Len(t, status, 2)
	assert.Contains(t, status[1].Message, "not selected any more")

	delete(at.refused, "c2")
	at.reconcile("r")
	assert.Equal(t, []v1.AlertRuleClusterStatus{{Name: "c1", Synced: true}}, at.rule("r").Status.Clusters)
}

// A VMRule the data plane refuses, because the operator is not installed say, is reported per cluster.
func TestAlertRuleReportsWriteErrors(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), metricRule("r", "c1"), logRule("l", "c1"))
	at.plane("c1").dyn.PrependReactor("patch", "vmrules", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server could not find the requested resource")
	})
	at.plane("c1").kube.PrependReactor("patch", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	at.reconcile("r")
	at.reconcile("l")
	assert.Equal(t, "apply VMRule: the server could not find the requested resource", at.rule("r").Status.Clusters[0].Message)
	assert.Equal(t, "apply the log rule: forbidden", at.rule("l").Status.Clusters[0].Message)

	broken := metricRule("b", "c1")
	broken.Spec.Metric = nil
	require.NoError(t, at.r.Create(context.Background(), broken))
	at.reconcile("b")
	assert.Equal(t, "a metric rule without its metric block", at.rule("b").Status.Clusters[0].Message)
	assert.Equal(t, "no dynamic client for the cluster", dataPlane{}.applyVMRule(context.Background(), metricRule("x"), "c").Error())
	assert.Error(t, dataPlane{}.deleteVMRule(context.Background(), "x"))
}

// Deleting a rule removes it from every cluster first; a cluster that is unreachable holds the deletion, one that no
// longer exists does not.
func TestAlertRuleDeletion(t *testing.T) {
	at := newAlertRuleTest(t, suiteCluster("c1"), suiteCluster("c2"), logRule("oom", "c1", "c2"))
	at.reconcile("oom")
	require.Contains(t, at.logRules("c1"), "oom")

	require.NoError(t, at.r.Delete(context.Background(), &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2"}}))
	require.NoError(t, at.r.Delete(context.Background(), at.rule("oom")))
	at.refused["c1"] = errors.New("unreachable")
	assert.Equal(t, alertRuleRetry, at.reconcile("oom").RequeueAfter)
	assert.NotNil(t, at.rule("oom"))

	delete(at.refused, "c1")
	at.reconcile("oom")
	assert.NotContains(t, at.logRules("c1"), "oom")
	err := at.r.Get(context.Background(), types.NamespacedName{Name: "oom"}, &v1.AlertRule{})
	assert.True(t, apierrors.IsNotFound(err), "the rule is still there: %v", err)
	assert.Equal(t, ctrlruntime.Result{}, at.reconcile("oom"))
}

// The clients of a cluster come from the factory ClusterReconciler keeps for it.
func TestFactoryClients(t *testing.T) {
	objects := commonutils.NewObjectManager()
	clients := factoryClients(objects)
	_, err := clients("c1")
	assert.Error(t, err)
	kube := kubefake.NewClientset()
	objects.AddOrReplace("c1", commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", kube))
	d, err := clients("c1")
	require.NoError(t, err)
	assert.Equal(t, kube, d.kube)
	assert.Nil(t, d.dynamic)
}

// Each step of writing to or removing from a data plane reports the step that failed.
func TestAlertRuleDataPlaneFailures(t *testing.T) {
	ctx := context.Background()
	fail := func(verb, resource string) func(*fakeDataPlane) {
		return func(p *fakeDataPlane) {
			reactor := func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New(verb + " refused") }
			if resource == "vmrules" {
				p.dyn.PrependReactor(verb, resource, reactor)
			} else {
				p.kube.PrependReactor(verb, resource, reactor)
			}
		}
	}
	withKey := func(p *fakeDataPlane) {
		_, err := p.kube.CoreV1().ConfigMaps(v1.AlertNamespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: v1.LogRulesConfigMap, Namespace: v1.AlertNamespace}, Data: map[string]string{"r": "{}"}},
			metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for name, tc := range map[string]struct {
		setup []func(*fakeDataPlane)
		run   func(dataPlane) error
		want  string
	}{
		"metric, reading the log rules": {[]func(*fakeDataPlane){fail("get", "configmaps")},
			func(d dataPlane) error { return d.sync(ctx, metricRule("r"), "c1") }, "remove the log rule: get refused"},
		"metric, removing the key": {[]func(*fakeDataPlane){withKey, fail("patch", "configmaps")},
			func(d dataPlane) error { return d.sync(ctx, metricRule("r"), "c1") }, "remove the log rule: patch refused"},
		"log, deleting the VMRule": {[]func(*fakeDataPlane){fail("delete", "vmrules")},
			func(d dataPlane) error { return d.sync(ctx, logRule("r"), "c1") }, "delete VMRule: delete refused"},
		"remove, deleting the VMRule": {[]func(*fakeDataPlane){fail("delete", "vmrules")},
			func(d dataPlane) error { return d.remove(ctx, "r") }, "delete VMRule: delete refused"},
		"remove, reading the log rules": {[]func(*fakeDataPlane){fail("get", "configmaps")},
			func(d dataPlane) error { return d.remove(ctx, "r") }, "remove the log rule: get refused"},
	} {
		p := &fakeDataPlane{kube: kubefake.NewClientset(), dyn: newFakeDynamic()}
		for _, s := range tc.setup {
			s(p)
		}
		err := tc.run(dataPlane{kube: p.kube, dynamic: p.dyn})
		if assert.Error(t, err, name) {
			assert.Equal(t, tc.want, err.Error(), name)
		}
	}
	// A key removed while the patch is on its way is gone all the same.
	p := &fakeDataPlane{kube: kubefake.NewClientset(), dyn: newFakeDynamic()}
	withKey(p)
	p.kube.PrependReactor("patch", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, v1.LogRulesConfigMap)
	})
	assert.NoError(t, dataPlane{kube: p.kube, dynamic: p.dyn}.removeLogRule(ctx, "r"))
}

// A selector that does not parse fails the reconcile, as the webhook would have refused it.
func TestAlertRuleBadSelector(t *testing.T) {
	rule := metricRule("r")
	rule.Spec.Clusters = v1.SuiteClusterSelector{Selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "a", Operator: "Near"}}}}
	at := newAlertRuleTest(t, rule)
	_, err := at.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "r"}})
	assert.Error(t, err)
	assert.Equal(t, ctrlruntime.Result{}, at.reconcile("missing"))
}

func TestClusterMessageIsBounded(t *testing.T) {
	long := make([]byte, maxClusterMessage+10)
	for i := range long {
		long[i] = 'x'
	}
	assert.Len(t, clusterMessage(errors.New(string(long))), maxClusterMessage)
}

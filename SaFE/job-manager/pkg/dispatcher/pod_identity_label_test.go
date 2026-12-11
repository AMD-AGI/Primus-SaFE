/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

var podIdentityLabelKeys = []string{v1.WorkspaceIdLabel, v1.WorkloadKindLabel}

// podTemplateLabelSets is podLabelSets without the object's own labels, unless an object is
// its own Pod template.
func podTemplateLabelSets(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload,
	rt *v1.ResourceTemplate) map[string]map[string]string {
	t.Helper()
	sets := podLabelSets(t, obj, workload, rt)
	if _, ok := sets["metadata.labels"]; !ok {
		delete(sets, "object")
	}
	return sets
}

// stripPodIdentityLabels removes the two labels from every Pod template of obj, which makes it
// an object dispatched before they were added.
func stripPodIdentityLabels(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, rt *v1.ResourceTemplate) {
	t.Helper()
	for _, path := range podTemplateLabelPaths(obj, workload, rt) {
		for _, key := range podIdentityLabelKeys {
			unstructured.RemoveNestedField(obj.Object, append(append([]string{}, path...), key)...)
		}
	}
}

// assertNoIdentityInSelectors fails when either label appears in a selector or label selector
// anywhere in the object.
func assertNoIdentityInSelectors(t *testing.T, node interface{}, where string) {
	t.Helper()
	switch v := node.(type) {
	case map[string]interface{}:
		for key, child := range v {
			if key == "selector" || key == "labelSelector" {
				out := string(jsonutils.MarshalSilently(child))
				for _, label := range podIdentityLabelKeys {
					assert.Assert(t, !strings.Contains(out, label), "%s: %s in %s.%s: %s", where, label, where, key, out)
				}
			}
			assertNoIdentityInSelectors(t, child, where+"."+key)
		}
	case []interface{}:
		for _, child := range v {
			assertNoIdentityInSelectors(t, child, where)
		}
	}
}

// Every kind SaFE renders gets the workspace and the kind on each Pod template when it is
// created, and on nothing else: not on the object (whose labels a MonarchMesh's Pods take) and
// in no selector.
func TestCreatedPodTemplatesCarryWorkspaceAndKind(t *testing.T) {
	for _, c := range userIdLabelCases(t) {
		t.Run(c.String(), func(t *testing.T) {
			obj, workload, err := renderUserIdLabelCase(t, c, "", nil)
			assert.NilError(t, err)
			sets := podTemplateLabelSets(t, obj, workload, c.rt)
			if commonworkload.IsMonarchMesh(workload) {
				assert.Equal(t, len(sets), 0)
			} else {
				assert.Assert(t, len(sets) > 0, "%s rendered no Pod template", c)
			}
			for where, labels := range sets {
				assert.Equal(t, labels[v1.WorkspaceIdLabel], workload.Spec.Workspace, where)
				assert.Equal(t, labels[v1.WorkloadKindLabel], workload.SpecKind(), where)
			}
			if _, ok := sets["metadata.labels"]; !ok {
				for _, key := range podIdentityLabelKeys {
					_, ok := obj.GetLabels()[key]
					assert.Assert(t, !ok, "%s on the object labels", key)
				}
			}
			assertNoIdentityInSelectors(t, obj.Object, c.String())
		})
	}
}

// A label a template already has on its Pod template keeps its value: the two labels are only
// added.
func TestCreateKeepsATemplatePodIdentityLabel(t *testing.T) {
	c := userIdLabelCases(t)[0]
	configmap, err := parseConfigmap(c.template)
	assert.NilError(t, err)
	tmpl, err := jsonutils.ParseYamlToJson(configmap.Data["template"])
	assert.NilError(t, err)
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: c.kind}
	c.mutate(workload)
	for _, path := range podTemplateLabelPaths(tmpl, workload, c.rt) {
		assert.NilError(t, unstructured.SetNestedField(tmpl.Object, "from-template",
			append(append([]string{}, path...), v1.WorkloadKindLabel)...))
	}
	out, err := json.Marshal(tmpl.Object)
	assert.NilError(t, err)
	configmap.Data["template"] = string(out)
	data, err := json.Marshal(configmap)
	assert.NilError(t, err)
	c.template = string(data)

	obj, workload, err := renderUserIdLabelCase(t, c, "", nil)
	assert.NilError(t, err)
	sets := podTemplateLabelSets(t, obj, workload, c.rt)
	assert.Assert(t, len(sets) > 1, "the case renders a master and a worker")
	for where, labels := range sets {
		assert.Equal(t, labels[v1.WorkloadKindLabel], "from-template", where)
		assert.Equal(t, labels[v1.WorkspaceIdLabel], workload.Spec.Workspace, where)
	}
}

// syncWorkloadToObject is the dispatcher's update path for a running object (Deployment,
// StatefulSet, the CI/CD scale set and every other application kind). Whatever spec change it
// writes, it keeps the Pod template labels the running object has: an object dispatched before
// the two labels existed does not get them, and one created with them keeps them.
func TestSyncKeepsPodTemplateLabels(t *testing.T) {
	changes := map[string]func(*v1.Workload){
		"image": func(w *v1.Workload) { w.Spec.Images[0] += "-v2" },
		"env":   func(w *v1.Workload) { w.Spec.Env["B8_SYNC"] = "changed" },
		"scale": func(w *v1.Workload) { w.Spec.Resources[0].Replica++ },
	}
	for _, c := range userIdLabelCases(t) {
		if !syncedKinds[c.kind] {
			continue
		}
		for _, legacy := range []bool{true, false} {
			for changeName, change := range changes {
				if changeName == "scale" && c.kind == common.CICDScaleRunnerSetKind {
					// A scale set's runner count is its min and max runners, not a replica count.
					continue
				}
				name := c.String() + "/" + changeName
				if legacy {
					name += "/dispatched-before"
				}
				t.Run(name, func(t *testing.T) {
					obj, workload, err := renderUserIdLabelCase(t, c, "", nil)
					assert.NilError(t, err)
					if legacy {
						stripPodIdentityLabels(t, obj, workload, c.rt)
					}
					before := podTemplateLabelSets(t, obj, workload, c.rt)
					r := reconcilerForCase(t, c, workload)
					change(workload)
					cs, read := proxyDynamicClient(t, obj)
					current, _ := read()
					assert.NilError(t, r.syncWorkloadToObject(context.Background(), workload, cs, current))
					synced, updates := read()
					assert.Equal(t, updates, 1, "the change must be written")
					assert.DeepEqual(t, podTemplateLabelSets(t, synced, workload, c.rt), before)
					assert.DeepEqual(t, synced.GetLabels(), obj.GetLabels())
					assertNoIdentityInSelectors(t, synced.Object, name)
				})
			}
		}
	}
}

// syncedKinds are the kinds of userIdLabelCases that processWorkload updates in place with
// syncWorkloadToObject (commonworkload.IsApplication, and the CI/CD scale set).
var syncedKinds = map[string]bool{
	common.DeploymentKind:         true,
	common.StatefulSetKind:        true,
	common.CICDScaleRunnerSetKind: true,
}

// reconcilerForCase returns a reconciler that serves the case's template, resource template
// and workspace, as renderUserIdLabelCase does.
func reconcilerForCase(t *testing.T, c userIdLabelCase, workload *v1.Workload) *DispatcherReconciler {
	t.Helper()
	configmap, err := parseConfigmap(c.template)
	assert.NilError(t, err)
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	assert.Equal(t, workspace.Name, workload.Spec.Workspace)
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	return &DispatcherReconciler{Client: fake.NewClientBuilder().
		WithObjects(configmap, c.rt, workspace).WithScheme(scheme).Build()}
}

// The CI/CD EphemeralRunner's update path, syncCICDEphemeralRunnerProxy, rewrites the proxy
// and the container env and leaves the Pod template labels as they are.
func TestEphemeralRunnerProxySyncKeepsPodTemplateLabels(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		r, w, _, rt := proxyDispatcherFixture(t, common.CICDEphemeralRunnerKind, false)
		obj, err := r.generateK8sObject(context.Background(), w, nil)
		assert.NilError(t, err)
		if legacy {
			stripPodIdentityLabels(t, obj, w, rt)
		} else {
			for where, labels := range podTemplateLabelSets(t, obj, w, rt) {
				assert.Equal(t, labels[v1.WorkloadKindLabel], common.CICDEphemeralRunnerKind, where)
			}
		}
		before := podTemplateLabelSets(t, obj, w, rt)
		assert.NilError(t, unstructured.SetNestedField(obj.Object, "http://drift.example.com", "spec", "proxy", "http", "url"))
		cs, read := proxyDynamicClient(t, obj)
		current, _ := read()
		assert.NilError(t, syncProxyFixture(context.Background(), r, w, cs, current, rt))
		synced, updates := read()
		assert.Equal(t, updates, 1, "legacy=%v: the drift must be written", legacy)
		assert.DeepEqual(t, podTemplateLabelSets(t, synced, w, rt), before)
	}
}

// applyWorkloadSpecToObject is what both paths share; on its own it never adds the two labels,
// so a running object that lacks them is written back without them.
func TestApplyWorkloadSpecDoesNotAddPodIdentityLabels(t *testing.T) {
	obj, err := jsonutils.ParseYamlToJson(jobutils.TestDeploymentData)
	assert.NilError(t, err)
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Group: "apps", Version: "v1", Kind: common.DeploymentKind}
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, "test")
	r := newGenReconciler(t)
	assert.NilError(t, r.applyWorkloadSpecToObject(context.Background(), nil, obj, workload, nil,
		jobutils.TestDeploymentResourceTemplate, nil))
	labels, found, err := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.Equal(t, labels[v1.K8sObjectIdLabel], workload.Name, "the sync path writes the Pod labels it always did")
	for _, key := range podIdentityLabelKeys {
		_, ok := labels[key]
		assert.Assert(t, !ok, "%s added on the sync path", key)
	}
}

// An InferaDeployment's and a DynamoGraphDeployment's Pods take their labels from each role's
// podLabels and labels; the two labels go there, next to what normalize put, and a value
// already there is kept.
func TestPodIdentityLabelsOnInferaAndDynamoRoles(t *testing.T) {
	infera := newInferaWorkload([]string{common.DynamoRoleFrontend, common.DynamoRolePrefill}, nil, []int{1, 1})
	infera.Spec.Workspace = "ws-1"
	obj := inferaObject(nil, nil)
	assert.NilError(t, normalizeInferaIDEP(obj, infera))
	assert.NilError(t, unstructured.SetNestedField(obj.Object, "kept", "spec", "services", "role1", "podLabels", v1.WorkspaceIdLabel))
	assert.NilError(t, addPodIdentityLabels(obj, infera, nil))
	for role, workspace := range map[string]string{"role0": "ws-1", "role1": "kept"} {
		labels, _, err := unstructured.NestedStringMap(obj.Object, "spec", "services", role, "podLabels")
		assert.NilError(t, err)
		assert.Equal(t, labels[v1.WorkspaceIdLabel], workspace, role)
		assert.Equal(t, labels[v1.WorkloadKindLabel], common.InferaDeploymentKind, role)
		assert.Equal(t, labels[v1.K8sObjectIdLabel], infera.Name, role)
	}
	_, found, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "services", "role0", "extraPodSpec", "metadata")
	assert.NilError(t, err)
	assert.Assert(t, !found, "an IDEP's extraPodSpec has no metadata")

	dynamo := buildDynamoTestWorkload("frontend,worker", nil)
	dynamo.Spec.Workspace = "ws-2"
	dgd := buildFakeDGD(2)
	assert.NilError(t, normalizeDynamoDGD(dgd, dynamo))
	assert.NilError(t, addPodIdentityLabels(dgd, dynamo, nil))
	for _, role := range []string{"role0", "role1"} {
		labels, _, err := unstructured.NestedStringMap(dgd.Object, "spec", "services", role, "labels")
		assert.NilError(t, err)
		assert.Equal(t, labels[v1.WorkspaceIdLabel], "ws-2", role)
		assert.Equal(t, labels[v1.WorkloadKindLabel], common.DynamoDeploymentKind, role)
	}
	assertNoIdentityInSelectors(t, obj.Object, "idep")
	assertNoIdentityInSelectors(t, dgd.Object, "dgd")
}

// A Service's selector, set on create and rewritten on update, never has the two labels.
func TestServiceSelectorHasNoPodIdentityLabels(t *testing.T) {
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Group: "apps", Version: "v1", Kind: common.DeploymentKind}
	for _, spec := range []*v1.Service{
		{ServiceType: corev1.ServiceTypeClusterIP},
		{ServiceType: corev1.ServiceTypeClusterIP, ExtraSelectors: map[string]string{"app": "x"}},
	} {
		selector := buildServiceSelector(workload, spec)
		for _, key := range podIdentityLabelKeys {
			_, ok := selector[key]
			assert.Assert(t, !ok, "%s in the Service selector", key)
		}
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"gotest.tools/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

// deploymentFixture is a Deployment object with the workload and resource template that render it.
func deploymentFixture(t *testing.T) (*unstructured.Unstructured, *v1.Workload, *v1.ResourceTemplate) {
	t.Helper()
	obj, err := jsonutils.ParseYamlToJson(jobutils.TestDeploymentData)
	assert.NilError(t, err)
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Group: "apps", Version: "v1", Kind: common.DeploymentKind}
	workload.Spec.Workspace = "ws-1"
	return obj, workload, jobutils.TestDeploymentResourceTemplate
}

// A Pod template with no labels yet gets a labels map holding the two.
func TestPodIdentityLabelsOnATemplateWithoutLabels(t *testing.T) {
	obj, workload, rt := deploymentFixture(t)
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "metadata", "labels")
	assert.NilError(t, addPodIdentityLabels(obj, workload, rt))
	labels, found, err := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.DeepEqual(t, labels, map[string]string{v1.WorkspaceIdLabel: "ws-1", v1.WorkloadKindLabel: common.DeploymentKind})
}

// A field on the way to the labels that is not an object fails the create rather than be overwritten, for each place
// the two labels go.
func TestPodIdentityLabelsFailOnAFieldThatIsNotAnObject(t *testing.T) {
	t.Run("Pod template", func(t *testing.T) {
		obj, workload, rt := deploymentFixture(t)
		assert.NilError(t, unstructured.SetNestedField(obj.Object, "not-an-object", "spec", "template"))
		assert.Assert(t, addPodIdentityLabels(obj, workload, rt) != nil)
	})
	t.Run("Pod template metadata", func(t *testing.T) {
		obj, workload, rt := deploymentFixture(t)
		assert.NilError(t, unstructured.SetNestedField(obj.Object, "not-an-object", "spec", "template", "metadata"))
		assert.Assert(t, addPodIdentityLabels(obj, workload, rt) != nil)
	})
	t.Run("InferaDeployment role", func(t *testing.T) {
		infera := newInferaWorkload([]string{common.DynamoRoleFrontend}, nil, []int{1})
		infera.Spec.Workspace = "ws-1"
		obj := inferaObject(nil, nil)
		assert.NilError(t, unstructured.SetNestedField(obj.Object, "not-an-object", "spec", "services", "role0"))
		assert.Assert(t, addPodIdentityLabels(obj, infera, nil) != nil)
	})
	t.Run("DynamoGraphDeployment service", func(t *testing.T) {
		dynamo := buildDynamoTestWorkload("frontend,worker", nil)
		dynamo.Spec.Workspace = "ws-1"
		dgd := buildFakeDGD(2)
		assert.NilError(t, unstructured.SetNestedField(dgd.Object, "not-an-object", "spec", "services", "role0"))
		assert.Assert(t, addPodIdentityLabels(dgd, dynamo, nil) != nil)
	})
}

// A workload with neither a workspace nor a kind has nothing to add, and the object is left as it is.
func TestPodIdentityLabelsWithNothingToAdd(t *testing.T) {
	obj, workload, rt := deploymentFixture(t)
	workload.Spec.Workspace = ""
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{}
	before := obj.DeepCopy()
	assert.NilError(t, addPodIdentityLabels(obj, workload, rt))
	assert.DeepEqual(t, obj.Object, before.Object)
}

// The create fails as an internal error when the labels cannot be added.
func TestGenerateK8sObjectFailsWhenThePodIdentityLabelsCannotBeAdded(t *testing.T) {
	r, w, _, _ := proxyDispatcherFixture(t, common.CICDEphemeralRunnerKind, false)
	patches := gomonkey.ApplyFunc(addPodIdentityLabels, func(*unstructured.Unstructured, *v1.Workload, *v1.ResourceTemplate) error {
		return errors.New("spec.template is not an object")
	})
	defer patches.Reset()
	_, err := r.generateK8sObject(context.Background(), w, nil)
	assert.Assert(t, err != nil && strings.Contains(err.Error(), "spec.template is not an object"), "%v", err)
}

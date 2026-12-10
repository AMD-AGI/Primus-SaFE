/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// TestRayJobPodsShareOneGang verifies that only an externally executed RayJob enables
// KubeRay gang scheduling and that the submitter, head and worker group templates carry
// the workload UID label.
func TestRayJobPodsShareOneGang(t *testing.T) {
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestRayWorkloadData.DeepCopy()
	workload.Spec.Workspace = workspace.Name
	workload.UID = types.UID("rayjob-gang-uid")
	workload.Spec.Resources = append(workload.Spec.Resources, workload.Spec.Resources[1])
	workload.Spec.Images = append(workload.Spec.Images, "test-image2")
	workload.Spec.EntryPoints = append(workload.Spec.EntryPoints, "sh -c test2.sh")

	configmap, err := parseConfigmap(TestRayJobTemplateConfig)
	assert.NilError(t, err)
	metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	adminClient := fake.NewClientBuilder().WithObjects(configmap, jobutils.TestRayJobResourceTemplate, workspace).WithScheme(scheme).Build()

	r := DispatcherReconciler{Client: adminClient}
	obj, err := r.generateK8sObject(context.Background(), workload, nil)
	assert.NilError(t, err)
	_, found := obj.GetLabels()[RayGangSchedulingLabel]
	assert.Assert(t, !found, "an internal RayJob must not enable gang scheduling")

	workload.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: v1.ExternalPlacementKubeScheduler}
	obj, err = r.generateK8sObject(context.Background(), workload, nil)
	assert.NilError(t, err)
	assert.Equal(t, obj.GetLabels()[RayGangSchedulingLabel], v1.TrueStr)
	// Submitter, head and the worker group the test template defines.
	for _, spec := range jobutils.TestRayJobResourceTemplate.Spec.ResourceSpecs[:3] {
		path := append(append(spec.PrePaths, spec.TemplatePaths...), "metadata", "labels")
		labels, found, err := jobutils.NestedMap(obj.Object, path)
		assert.NilError(t, err)
		assert.Assert(t, found, "no labels at %v", path)
		assert.Equal(t, labels[v1.WorkloadUidLabel], string(workload.UID), "at %v", path)
	}
}

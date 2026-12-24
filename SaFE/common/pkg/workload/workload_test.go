/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

func TestGithubRunnerStartScriptUsesCompleteAtomicState(t *testing.T) {
	script := GithubRunnerStartScript()
	assert.Assert(t, strings.Contains(script,
		`[ ! -f "${STATE_DIR}/.credentials" ] || [ ! -f "${STATE_DIR}/.runner" ]`))
	assert.Assert(t, strings.Contains(script,
		`mv -f "${STATE_DIR}/.credentials.tmp" "${STATE_DIR}/.credentials"`))
	assert.Assert(t, strings.Contains(script,
		`mv -f "${STATE_DIR}/.runner.tmp" "${STATE_DIR}/.runner"`))
	assert.Assert(t, strings.Index(script, `STATE_DIR="${GITHUB_RUNNER_STATE_ROOT}/${POD_NAME}"`) >
		strings.Index(script, `GITHUB_RUNNER_STATE_ROOT and POD_NAME are required`))
}

func TestGithubRunnerStopScriptRemovesOnlyWhenLeavingPool(t *testing.T) {
	script := GithubRunnerStopScript()
	assert.Assert(t, strings.Contains(script, `./config.sh remove --unattended`))
	assert.Assert(t, strings.Contains(script, `should_deregister`))
	assert.Assert(t, strings.Contains(script, `deletionTimestamp`))
	assert.Assert(t, strings.Contains(script, `[ "${ORDINAL}" -ge "${REPLICAS}" ]`))
	assert.Assert(t, strings.Contains(script, `rm -rf "${STATE_DIR}"`))
	assert.Assert(t, strings.Contains(script, "github runner deregister failed; keeping ${STATE_DIR}"))
}

func TestGetK8sServiceName(t *testing.T) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Labels: map[string]string{}},
		Spec:       v1.WorkloadSpec{Service: &v1.Service{Name: "spec-service"}},
	}
	assert.Equal(t, GetK8sServiceName(workload), "spec-service")

	v1.SetLabel(workload, v1.ServiceNameLabel, "label-service")
	assert.Equal(t, GetK8sServiceName(workload), "label-service")

	workload.Spec.Service = nil
	v1.RemoveLabel(workload, v1.ServiceNameLabel)
	assert.Equal(t, GetK8sServiceName(workload), "workload")
}

func TestGetK8sServiceOwner(t *testing.T) {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:   "service",
		Labels: map[string]string{v1.WorkloadIdLabel: "workload"},
	}}
	assert.Equal(t, GetK8sServiceOwner(service), "workload")

	delete(service.Labels, v1.WorkloadIdLabel)
	assert.Equal(t, GetK8sServiceOwner(service), "service")
}

func genMockWorkload(clusterName, workspace string) *v1.Workload {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: commonutils.GenerateName("workload"),
			Labels: map[string]string{
				v1.ClusterIdLabel:   clusterName,
				v1.WorkspaceIdLabel: workspace,
			},
		},
		Spec: v1.WorkloadSpec{
			Workspace: workspace,
			GroupVersionKind: v1.GroupVersionKind{
				Group:   "kubeflow.org",
				Kind:    common.PytorchJobKind,
				Version: "v1",
			},
			Resources: []v1.WorkloadResource{{
				Replica: 2,
				CPU:     "64",
				Memory:  "1024Gi",
				GPU:     "8",
				GPUName: common.AmdGpu,
			}},
		},
	}
	return workload
}

func TestGetWorkloadsOfWorkspace(t *testing.T) {
	workload1 := genMockWorkload("cluster1", "workspace1")
	workload1.Labels["key"] = "val"
	workload2 := genMockWorkload("cluster1", "workspace2")
	workload3 := genMockWorkload("cluster2", "workspace1")
	cli := fake.NewClientBuilder().WithObjects(workload1, workload2, workload3).WithScheme(scheme.Scheme).Build()

	result, err := GetWorkloadsOfWorkspace(context.Background(), cli, "cluster1", []string{"workspace1"}, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(result) == 1, true)
	assert.Equal(t, result[0].Name == workload1.Name, true)

	filter := func(w *v1.Workload) bool {
		if w.GetLabels()["key"] == "val" {
			return true
		}
		return false
	}
	result, err = GetWorkloadsOfWorkspace(context.Background(), cli, "cluster1", []string{"workspace1"}, filter)
	assert.NilError(t, err)
	assert.Assert(t, len(result) == 0)
}

func TestConvertToPodResource(t *testing.T) {
	tests := []struct {
		name     string
		workload *v1.Workload
		gotError bool
	}{
		{
			"success",
			&v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{{
						CPU:     "64",
						Memory:  "100Mi",
						GPU:     "1",
						GPUName: common.AmdGpu,
					}},
				},
			},
			false,
		},
		{
			"Invalid cpu",
			&v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{{
						Replica: 1,
						CPU:     "-64",
						Memory:  "100Ki",
					}},
				},
			},
			true,
		},
		{
			"Invalid memory",
			&v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{{
						Replica: 1,
						CPU:     "64",
						Memory:  "1000abc",
					}},
				},
			},
			true,
		},
		{
			"Invalid gpu",
			&v1.Workload{
				Spec: v1.WorkloadSpec{
					Resources: []v1.WorkloadResource{{
						Replica: 2,
						CPU:     "10",
						Memory:  "10Mi",
						GPU:     "-1",
						GPUName: common.AmdGpu,
					}},
				},
			},
			true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := GetPodResourceList(&test.workload.Spec.Resources[0])
			assert.Equal(t, err != nil, test.gotError)
		})
	}
}

func TestGetWorkloadTemplate(t *testing.T) {
	mockScheme := runtime.NewScheme()
	err := v1.AddToScheme(mockScheme)
	assert.NilError(t, err)
	err = corev1.AddToScheme(mockScheme)
	assert.NilError(t, err)

	configmap1 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "configmap1",
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.WorkloadVersionLabel: "v1", v1.WorkloadKindLabel: "kind1"},
		},
	}
	configmap2 := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "configmap2",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{v1.WorkloadVersionLabel: "v1", v1.WorkloadKindLabel: "kind2",
				v1.WorkloadDefaultLabel: "true"},
		},
	}
	cli := fake.NewClientBuilder().WithObjects(configmap1, configmap2).WithScheme(mockScheme).Build()
	workload := &v1.Workload{
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{
				Kind:    "kind2",
				Version: "v1",
			},
		},
	}
	resp, err := GetWorkloadTemplate(context.Background(), cli, workload.ToSchemaGVK(), "")
	assert.NilError(t, err)
	assert.Equal(t, resp.Name, configmap2.Name)
}

func TestGetWorkloadTemplateByCluster(t *testing.T) {
	mockScheme := runtime.NewScheme()
	assert.NilError(t, v1.AddToScheme(mockScheme))
	assert.NilError(t, corev1.AddToScheme(mockScheme))

	newTemplate := func(name, clusterId string, isDefault bool) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.WorkloadVersionLabel: "v1", v1.WorkloadKindLabel: "kind1"},
		}}
		if clusterId != "" {
			cm.Labels[v1.ClusterIdLabel] = clusterId
		}
		if isDefault {
			cm.Labels[v1.WorkloadDefaultLabel] = "true"
		}
		return cm
	}
	cli := fake.NewClientBuilder().WithScheme(mockScheme).WithObjects(
		newTemplate("cluster-a", "a", false), newTemplate("cluster-base", "base", true)).Build()
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "kind1"}

	resp, err := GetWorkloadTemplate(context.Background(), cli, gvk, "a")
	assert.NilError(t, err)
	assert.Equal(t, resp.Name, "cluster-a")

	// A cluster without a dedicated template falls back to the default template.
	resp, err = GetWorkloadTemplate(context.Background(), cli, gvk, "b")
	assert.NilError(t, err)
	assert.Equal(t, resp.Name, "cluster-base")

	resp, err = GetWorkloadTemplate(context.Background(), cli, gvk, "")
	assert.NilError(t, err)
	assert.Equal(t, resp.Name, "cluster-base")

	// A template without the default label is never a fallback.
	cli = fake.NewClientBuilder().WithScheme(mockScheme).WithObjects(newTemplate("cluster-a", "a", false)).Build()
	_, err = GetWorkloadTemplate(context.Background(), cli, gvk, "b")
	assert.Assert(t, err != nil)
}

func TestGetResourcePerNode(t *testing.T) {
	workload := &v1.Workload{
		Spec: v1.WorkloadSpec{
			Resources: []v1.WorkloadResource{{
				CPU:     "8",
				Memory:  "128",
				Replica: 3,
			}},
		},
		Status: v1.WorkloadStatus{
			Pods: []v1.WorkloadPod{
				{AdminNodeName: "n1"},
				{AdminNodeName: "n2"},
				{AdminNodeName: "n1"}},
		},
	}
	allResourcePerNode, err := GetResourcesPerNode(workload, "")
	assert.NilError(t, err)
	res, ok := allResourcePerNode["n1"]
	assert.Equal(t, ok, true)
	assert.Equal(t, quantity.Equal(res, corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(16, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(256, resource.BinarySI),
	}), true)

	res, ok = allResourcePerNode["n2"]
	assert.Equal(t, ok, true)
	assert.Equal(t, quantity.Equal(res, corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(8, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(128, resource.BinarySI),
	}), true)

	_, ok = allResourcePerNode["n3"]
	assert.Equal(t, ok, false)
}

func TestGetWorkloadResourceUsage(t *testing.T) {
	n1 := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "n1",
			Labels: map[string]string{
				v1.ClusterIdLabel: "c1",
			},
		},
		Status: v1.NodeStatus{
			MachineStatus: v1.MachineStatus{
				Phase: v1.NodeReady,
			},
			ClusterStatus: v1.NodeClusterStatus{
				Phase: v1.NodeManaged,
			},
		},
	}
	n2 := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "n2",
			Labels: map[string]string{
				v1.ClusterIdLabel: "c1",
			},
		},
		Status: v1.NodeStatus{
			MachineStatus: v1.MachineStatus{
				Phase: v1.NodeReady,
			},
			ClusterStatus: v1.NodeClusterStatus{
				Phase: v1.NodeManaged,
			},
		},
	}
	n3 := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "n3",
		},
	}
	workload1 := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "workload1",
			Labels: map[string]string{
				v1.ClusterIdLabel: "c1",
			},
		},
		Spec: v1.WorkloadSpec{
			Resources: []v1.WorkloadResource{{
				CPU:     "8",
				Memory:  "10",
				Replica: 3,
			}},
		},
		Status: v1.WorkloadStatus{
			Pods: []v1.WorkloadPod{
				{AdminNodeName: "n1", ResourceId: 0},
				{AdminNodeName: "n2", Phase: corev1.PodSucceeded, ResourceId: 0},
				{AdminNodeName: "n3", ResourceId: 0}},
		},
	}

	mockClient := fake.NewClientBuilder().WithObjects(n1, n2, n3, workload1).WithScheme(scheme.Scheme).Build()
	filterFunc := func(nodeName string) bool {
		n := &v1.Node{}
		if err := mockClient.Get(
			context.Background(), client.ObjectKey{Name: nodeName}, n); err != nil {
			return true
		}
		if !n.IsAvailable(false) {
			return true
		}
		return false
	}
	totalResource, availableResource, availableNodes, err := GetWorkloadResourceUsage(workload1, filterFunc)
	assert.NilError(t, err)
	assert.Equal(t, totalResource.Cpu().Value(), int64(16))
	assert.Equal(t, totalResource.Memory().Value(), int64(20))
	assert.Equal(t, availableResource.Cpu().Value(), int64(8))
	assert.Equal(t, availableResource.Memory().Value(), int64(10))
	assert.Equal(t, len(availableNodes), 1)
	assert.Equal(t, availableNodes[0], "n1")
}

func TestIsResourceEqual(t *testing.T) {
	workload1 := genMockWorkload("cluster1", "workspace1")
	workload2 := genMockWorkload("cluster1", "workspace2")
	resp := IsResourceEqual(workload1, workload2)
	assert.Equal(t, resp, true)

	workload2.Spec.Resources[0].CPU = "256"
	resp = IsResourceEqual(workload1, workload2)
	assert.Equal(t, resp, false)
}

func TestGeneral(t *testing.T) {
	workload := genMockWorkload("cluster1", "workspace1")
	assert.Equal(t, GetScope(workload), v1.TrainScope)
	assert.Equal(t, IsApplication(workload), false)
}

func TestMigrateResourceToResources(t *testing.T) {
	tests := []struct {
		name             string
		resource         v1.WorkloadResource
		kind             string
		expectedLen      int
		expectedReplicas []int
	}{
		{
			name: "PyTorchJob with Replica=1 creates single element array",
			resource: v1.WorkloadResource{
				Replica: 1,
				CPU:     "8",
				GPU:     "2",
				Memory:  "64Gi",
			},
			kind:             common.PytorchJobKind,
			expectedLen:      1,
			expectedReplicas: []int{1},
		},
		{
			name: "PyTorchJob with Replica=2 creates two element array",
			resource: v1.WorkloadResource{
				Replica: 2,
				CPU:     "8",
				GPU:     "2",
				Memory:  "64Gi",
			},
			kind:             common.PytorchJobKind,
			expectedLen:      2,
			expectedReplicas: []int{1, 1},
		},
		{
			name: "PyTorchJob with Replica=3 creates two element array with correct replicas",
			resource: v1.WorkloadResource{
				Replica: 3,
				CPU:     "8",
				GPU:     "2",
				Memory:  "64Gi",
			},
			kind:             common.PytorchJobKind,
			expectedLen:      2,
			expectedReplicas: []int{1, 2},
		},
		{
			name: "Deployment keeps original Replica (single element)",
			resource: v1.WorkloadResource{
				Replica: 3,
				CPU:     "8",
				GPU:     "2",
				Memory:  "64Gi",
			},
			kind:             common.DeploymentKind,
			expectedLen:      1,
			expectedReplicas: []int{3},
		},
		{
			name: "PyTorchJob with Replica=0 creates single element array",
			resource: v1.WorkloadResource{
				Replica: 0,
				CPU:     "8",
				Memory:  "64Gi",
			},
			kind:        common.PytorchJobKind,
			expectedLen: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConvertResourceToList(tt.resource, tt.kind)

			// Check length
			assert.Equal(t, len(result), tt.expectedLen, "resources count mismatch")

			// Check replicas
			for i, expectedReplica := range tt.expectedReplicas {
				assert.Equal(t, result[i].Replica, expectedReplica, "Replica mismatch at index %d", i)
			}

			// Check other fields are preserved
			for i := range result {
				assert.Equal(t, result[i].CPU, tt.resource.CPU, "CPU mismatch at index %d", i)
				assert.Equal(t, result[i].GPU, tt.resource.GPU, "GPU mismatch at index %d", i)
				assert.Equal(t, result[i].Memory, tt.resource.Memory, "Memory mismatch at index %d", i)
			}
		})
	}
}

func wlKind(kind string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", Annotations: map[string]string{}, Labels: map[string]string{}}}
	w.Spec.GroupVersionKind.Kind = kind
	return w
}

func TestGetScope(t *testing.T) {
	assert.Equal(t, GetScope(wlKind(common.PytorchJobKind)), v1.TrainScope)
	assert.Equal(t, GetScope(wlKind(common.DeploymentKind)), v1.InferScope)
	assert.Equal(t, GetScope(wlKind(common.AuthoringKind)), v1.AuthoringScope)
	assert.Equal(t, GetScope(wlKind(common.CICDScaleRunnerSetKind)), v1.CICDScope)
	assert.Equal(t, GetScope(wlKind(common.CICDGithubRunnerKind)), v1.CICDScope)
	assert.Equal(t, GetScope(wlKind(common.RayJobKind)), v1.RayScope)
	assert.Equal(t, GetScope(wlKind(common.SandboxKind)), v1.SandboxScope)
	assert.Equal(t, GetScope(wlKind(common.AtomKind)), v1.InferScope)
	assert.Equal(t, GetScope(wlKind(common.SGLangRouterKind)), v1.InferScope)
	assert.Equal(t, GetScope(wlKind("Unknown")), v1.WorkspaceScope(""))
}

func TestKindPredicates(t *testing.T) {
	assert.Assert(t, IsApplication(wlKind(common.DeploymentKind)))
	assert.Assert(t, IsApplication(wlKind(common.StatefulSetKind)))
	assert.Assert(t, IsApplication(wlKind(common.CICDGithubRunnerKind)))
	assert.Assert(t, !IsApplication(wlKind(common.JobKind)))
	assert.Assert(t, IsAuthoring(wlKind(common.AuthoringKind)))
	assert.Assert(t, !IsAuthoring(wlKind(common.JobKind)))
	assert.Assert(t, IsCICD(wlKind(common.CICDScaleRunnerSetKind)))
	assert.Assert(t, IsCICD(wlKind(common.CICDEphemeralRunnerKind)))
	assert.Assert(t, IsCICD(wlKind(common.CICDGithubRunnerKind)))
	assert.Assert(t, !IsCICD(wlKind(common.JobKind)))
	assert.Assert(t, IsCICDGithubRunner(wlKind(common.CICDGithubRunnerKind)))
	assert.Assert(t, !IsCICDGithubRunner(wlKind(common.JobKind)))
	assert.Assert(t, IsCICDScalingRunnerSet(wlKind(common.CICDScaleRunnerSetKind)))
	assert.Assert(t, !IsCICDScalingRunnerSet(wlKind(common.JobKind)))
	assert.Assert(t, IsCICDEphemeralRunner(wlKind(common.CICDEphemeralRunnerKind)))
	assert.Assert(t, !IsCICDEphemeralRunner(wlKind(common.JobKind)))
	assert.Assert(t, IsTorchFT(wlKind(common.TorchFTKind)))
	assert.Assert(t, !IsTorchFT(wlKind(common.JobKind)))
	assert.Assert(t, IsRayJob(wlKind(common.RayJobKind)))
	assert.Assert(t, !IsRayJob(wlKind(common.JobKind)))
	assert.Assert(t, IsDynamoDeployment(wlKind(common.DynamoDeploymentKind)))
	assert.Assert(t, IsInferaDeployment(wlKind(common.InferaDeploymentKind)))
	assert.Assert(t, IsAtom(wlKind(common.AtomKind)))
	assert.Assert(t, !IsAtom(wlKind(common.DeploymentKind)))
	assert.Assert(t, IsSGLangRouter(wlKind(common.SGLangRouterKind)))
	assert.Assert(t, !IsSGLangRouter(wlKind(common.AtomKind)))
	assert.Assert(t, IsApplication(wlKind(common.AtomKind)))
	assert.Assert(t, IsApplication(wlKind(common.SGLangRouterKind)))
	assert.Assert(t, IsMonarchJob(wlKind(common.MonarchJob)))
	assert.Assert(t, !IsMonarchJob(wlKind(common.JobKind)))
	assert.Assert(t, IsMonarchMesh(wlKind(common.MonarchMesh)))
	assert.Assert(t, !IsMonarchMesh(wlKind(common.JobKind)))
	assert.Assert(t, IsSandBox(wlKind(common.SandboxKind)))
	assert.Assert(t, !IsSandBox(wlKind(common.JobKind)))
}

func TestAtomRoleContract(t *testing.T) {
	w := wlKind(common.AtomKind)
	assert.DeepEqual(t, GetWorkloadGVK(w), []schema.GroupVersionKind{AtomDeploymentGVK()})
	assert.Equal(t, AtomRoleObjectName("atom1", common.AtomRoleRouter), "atom1")
	assert.Equal(t, AtomRoleObjectName("atom1", common.AtomRolePrefill), "atom1-prefill")
	assert.Equal(t, AtomRoleObjectName("atom1", common.AtomRoleDecode), "atom1-decode")
	assert.Equal(t, AtomRoleIndex(common.AtomRolePrefill), 1)
	assert.Equal(t, AtomServiceEndpoint("atom1-prefill", "ws", common.AtomPrefillPort),
		"http://atom1-prefill.ws.svc.cluster.local:8010")
	assert.DeepEqual(t, GetWorkloadGVK(wlKind(common.SGLangRouterKind)), []schema.GroupVersionKind{AtomDeploymentGVK()})
	assert.Equal(t, AtomListenPort(0, "", common.AtomRolePrefill), common.AtomPrefillPort)
	assert.Equal(t, AtomListenPort(0, "python --port 18010", common.AtomRolePrefill), 18010)
	assert.Equal(t, AtomListenPort(18000, "python --port 8000", common.AtomRoleRouter), 18000)
	assert.Equal(t, AtomBootstrapPort("", common.AtomRoleDecode), common.AtomDecodeBootstrapPort)
	assert.Equal(t, AtomBootstrapPort("python --disaggregation-bootstrap-port 19098", common.AtomRoleDecode), 19098)
	assert.Equal(t, AtomBootstrapPort("python --disaggregation-bootstrap-port 1", common.AtomRoleRouter), 0)
}

func TestGetUsedHostPortsRegistersSGLangRouterEngines(t *testing.T) {
	mockScheme := runtime.NewScheme()
	assert.NilError(t, v1.AddToScheme(mockScheme))
	router := wlKind(common.SGLangRouterKind)
	router.Name = "sglang1"
	v1.SetLabel(router, v1.ClusterIdLabel, "c1")
	router.Spec.Env = map[string]string{common.MNSSHPortEnv: "2233"}
	router.Spec.Resources = []v1.WorkloadResource{{}, {RdmaResource: "1k"}, {RdmaResource: "1k"}}
	router.Spec.EntryPoints = []string{
		"python --port 8000",
		"python --port 18010 --disaggregation-bootstrap-port 18998",
		"python --port 18020 --disaggregation-bootstrap-port 19098",
	}
	cli := fake.NewClientBuilder().WithScheme(mockScheme).WithObjects(router).Build()

	ports := GetUsedHostPorts(context.Background(), cli, "c1")

	for _, port := range []int{18010, 18998, 18020, 19098, 2233, 2243} {
		_, ok := ports[port]
		assert.Assert(t, ok)
	}
	_, routerRegistered := ports[8000]
	assert.Assert(t, !routerRegistered)
}

func TestIsOpsJob(t *testing.T) {
	w := wlKind(common.JobKind)
	assert.Assert(t, !IsOpsJob(w))
	v1.SetLabel(w, v1.OpsJobIdLabel, "job-1")
	assert.Assert(t, IsOpsJob(w))
}

func TestDynamoHelpers(t *testing.T) {
	// non-dynamo -> nil roles
	assert.Assert(t, GetDynamoServiceRoles(wlKind(common.JobKind)) == nil)

	d := wlKind(common.DynamoDeploymentKind)
	// annotation-driven roles
	v1.SetAnnotation(d, v1.DynamoServiceRolesAnnotation, "frontend, worker , planner")
	assert.Assert(t, reflect.DeepEqual(GetDynamoServiceRoles(d), []string{"frontend", "worker", "planner"}))

	// fallback by resource count
	d2 := wlKind(common.DynamoDeploymentKind)
	d2.Spec.Resources = []v1.WorkloadResource{{}, {}}
	assert.Equal(t, len(GetDynamoServiceRoles(d2)), 2)
	d3 := wlKind(common.DynamoDeploymentKind)
	d3.Spec.Resources = []v1.WorkloadResource{{}, {}, {}}
	assert.Equal(t, len(GetDynamoServiceRoles(d3)), 3)
	d4 := wlKind(common.DynamoDeploymentKind)
	d4.Spec.Resources = []v1.WorkloadResource{{}}
	assert.Assert(t, GetDynamoServiceRoles(d4) == nil)

	// backends / frameworks default + set
	assert.Equal(t, GetDynamoKVTransferBackend(d2), common.DynamoDefaultKVBackend)
	v1.SetAnnotation(d, v1.DynamoKVTransferBackendAnnotation, "mori")
	assert.Equal(t, GetDynamoKVTransferBackend(d), "mori")
	assert.Equal(t, GetDynamoBackendFramework(d2), common.DynamoDefaultBackendFramework)
	v1.SetAnnotation(d, v1.DynamoBackendFrameworkAnnotation, "vllm")
	assert.Equal(t, GetDynamoBackendFramework(d), "vllm")

	// multinode roles
	assert.Assert(t, GetDynamoMultinodeRoles(d2) == nil)
	v1.SetAnnotation(d, v1.DynamoMultinodeRolesAnnotation, "worker")
	assert.Assert(t, reflect.DeepEqual(GetDynamoMultinodeRoles(d), []string{"worker"}))
	assert.Assert(t, IsDynamoMultinodeRole(d, "worker"))
	assert.Assert(t, !IsDynamoMultinodeRole(d, "frontend"))
}

func TestInferaHelpers(t *testing.T) {
	assert.Assert(t, GetInferaServiceRoles(wlKind(common.JobKind)) == nil)
	o := wlKind(common.InferaDeploymentKind)
	v1.SetAnnotation(o, v1.InferaServiceRolesAnnotation, "frontend,prefill,decode")
	assert.Equal(t, len(GetInferaServiceRoles(o)), 3)

	o2 := wlKind(common.InferaDeploymentKind)
	o2.Spec.Resources = []v1.WorkloadResource{{}, {}}
	assert.Equal(t, len(GetInferaServiceRoles(o2)), 2)
	o3 := wlKind(common.InferaDeploymentKind)
	o3.Spec.Resources = []v1.WorkloadResource{{}, {}, {}}
	assert.Equal(t, len(GetInferaServiceRoles(o3)), 3)

	assert.Equal(t, GetInferaKVTransferBackend(o2), common.InferaDefaultKVBackend)
	v1.SetAnnotation(o, v1.InferaKVTransferBackendAnnotation, "nixl")
	assert.Equal(t, GetInferaKVTransferBackend(o), "nixl")
	assert.Equal(t, GetInferaBackendFramework(o2), common.InferaDefaultBackendFramework)
	v1.SetAnnotation(o, v1.InferaBackendFrameworkAnnotation, "sglang")
	assert.Equal(t, GetInferaBackendFramework(o), "sglang")

	assert.Assert(t, GetInferaMultinodeRoles(o2) == nil)
	v1.SetAnnotation(o, v1.InferaMultinodeRolesAnnotation, "decode")
	assert.Assert(t, IsInferaMultinodeRole(o, "decode"))
	assert.Assert(t, !IsInferaMultinodeRole(o, "frontend"))
}

func TestGeneratePriorityAndReason(t *testing.T) {
	assert.Equal(t, GenerateDispatchReason(3), "run_3_times")
	assert.Equal(t, GeneratePriority(common.HighPriorityInt), common.HighPriority)
	assert.Equal(t, GeneratePriority(common.MedPriorityInt), common.MedPriority)
	assert.Equal(t, GeneratePriority(-100), common.LowPriority)
	assert.Equal(t, GeneratePriority(common.HighPriorityInt+1), common.HighPriority)
	assert.Equal(t, GeneratePriority(100), common.HighPriority)
	assert.Assert(t, GeneratePriorityClass(wlKind(common.JobKind)) != "")
}

func TestGeneratePriorityClassExternal(t *testing.T) {
	assert.Equal(t, ExternalPriorityClass(common.HighPriority), v1.ExternalPriorityClassHigh)
	assert.Equal(t, ExternalPriorityClass(common.MedPriority), v1.ExternalPriorityClassMed)
	assert.Equal(t, ExternalPriorityClass(common.LowPriority), v1.ExternalPriorityClassLow)

	native := wlKind(common.JobKind)
	v1.SetLabel(native, v1.ClusterIdLabel, "crusoe")
	native.Spec.Priority = common.HighPriorityInt
	assert.Equal(t, GeneratePriorityClass(native), "crusoe-high-priority")

	external := native.DeepCopy()
	external.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "c1"}
	assert.Equal(t, GeneratePriorityClass(external), v1.ExternalPriorityClassHigh)

	external.Spec.Priority = common.MedPriorityInt
	assert.Equal(t, GeneratePriorityClass(external), v1.ExternalPriorityClassMed)
	external.Spec.Priority = common.LowPriorityInt
	assert.Equal(t, GeneratePriorityClass(external), v1.ExternalPriorityClassLow)

	empty := native.DeepCopy()
	empty.Status.ExternalExecution = &v1.WorkloadExternalExecution{}
	assert.Equal(t, GeneratePriorityClass(empty), "crusoe-high-priority",
		"empty ExternalExecution must not select external PriorityClass")

	kube := native.DeepCopy()
	kube.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler,
	}
	assert.Equal(t, GeneratePriorityClass(kube), v1.ExternalPriorityClassHigh)
}

// TestPodSpecSegmentAgreesAcrossKindNamespaces is the regression guard for the
// asymmetry PodSpecSegment exists to prevent.
//
// The writers resolve the segment from the SaFE Workload kind; the readers
// resolve it from the rendered CR kind on the ResourceTemplate's GVK. Those are
// different strings whenever SaFE's abstraction is named differently from the
// object it renders (DynamoDeployment -> DynamoGraphDeployment). If only one
// spelling is listed in the switch, the other falls through to "spec", the
// readers look somewhere the writers never wrote, drift detection concludes
// "unchanged", and spec updates are dropped without an error.
func TestPodSpecSegmentAgreesAcrossKindNamespaces(t *testing.T) {
	// workloadKind -> CR kind rendered from it, as declared by the shipped
	// ResourceTemplates (spec.groupVersionKind.kind).
	pairs := []struct {
		workloadKind string
		crKind       string
		want         string
	}{
		{common.DynamoDeploymentKind, common.DynamoGraphDeploymentKind, ""},
		{common.InferaDeploymentKind, common.InferaDeploymentKind, ""},
		{common.MonarchMesh, common.MonarchMesh, "podTemplate"},
		{common.DeploymentKind, common.DeploymentKind, "spec"},
		{common.StatefulSetKind, common.StatefulSetKind, "spec"},
		{common.AuthoringKind, common.PytorchJobKind, "spec"},
		{common.UnifiedJobKind, common.PytorchJobKind, "spec"},
		{common.RayJobKind, common.RayJobKind, "spec"},
	}

	for _, p := range pairs {
		t.Run(p.workloadKind+"->"+p.crKind, func(t *testing.T) {
			fromWriter := PodSpecSegment(p.workloadKind)
			fromReader := PodSpecSegment(p.crKind)
			assert.Equal(t, fromWriter, p.want)
			assert.Equal(t, fromReader, p.want)
			assert.Equal(t, fromWriter, fromReader)
		})
	}
}

// TestBuildPodSpecPathOmitsEmptySegment pins the inline-PodSpec shape: an empty
// segment must vanish rather than become a "" map key, and the result must not
// alias the caller's slice.
func TestBuildPodSpecPathOmitsEmptySegment(t *testing.T) {
	tmpl := []string{"spec", "services", "role0", "extraPodSpec"}

	inline := BuildPodSpecPath(tmpl, PodSpecSegment(common.DynamoGraphDeploymentKind), "containers")
	assert.DeepEqual(t, inline,
		[]string{"spec", "services", "role0", "extraPodSpec", "containers"})

	wrapped := BuildPodSpecPath([]string{"spec", "template"},
		PodSpecSegment(common.DeploymentKind), "containers")
	assert.DeepEqual(t, wrapped, []string{"spec", "template", "spec", "containers"})

	// The caller's slice is untouched even though it has spare capacity.
	base := make([]string, 2, 8)
	base[0], base[1] = "spec", "template"
	_ = BuildPodSpecPath(base, "spec", "containers")
	assert.Equal(t, len(base), 2)
	assert.DeepEqual(t, base[:2], []string{"spec", "template"})
}

// TestResolvePodSpecPathUsesDeclaredPaths pins the declared-data path: when the
// ResourceTemplate carries podSpecPaths, that is where the pod spec is, for
// every kind.
func TestResolvePodSpecPathUsesDeclaredPaths(t *testing.T) {
	cases := []struct {
		name string
		spec v1.ResourceSpec
		kind string
		want []string
	}{
		{
			name: "inline pod spec",
			spec: v1.ResourceSpec{
				PrePaths:      []string{"spec", "services", "role0"},
				TemplatePaths: []string{"extraPodSpec"},
				PodSpecPaths:  []string{"extraPodSpec"},
			},
			kind: common.InferaDeploymentKind,
			want: []string{"spec", "services", "role0", "extraPodSpec", "containers"},
		},
		{
			name: "pod template wrapper",
			spec: v1.ResourceSpec{
				PrePaths:      []string{"spec"},
				TemplatePaths: []string{"template"},
				PodSpecPaths:  []string{"template", "spec"},
			},
			kind: common.DeploymentKind,
			want: []string{"spec", "template", "spec", "containers"},
		},
		{
			name: "no pod template",
			spec: v1.ResourceSpec{
				PrePaths:     []string{"spec"},
				PodSpecPaths: []string{"podTemplate"},
			},
			kind: common.MonarchMesh,
			want: []string{"spec", "podTemplate", "containers"},
		},
		{
			// The declared path wins over the kind default, which is what lets a
			// new kind ship without a code change.
			name: "declared path overrides the kind default",
			spec: v1.ResourceSpec{
				PrePaths:      []string{"spec"},
				TemplatePaths: []string{"template"},
				PodSpecPaths:  []string{"somewhereElse"},
			},
			kind: common.DeploymentKind,
			want: []string{"spec", "somewhereElse", "containers"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.DeepEqual(t, ResolvePodSpecPath(&c.spec, c.kind, "containers"), c.want)
		})
	}
}

// TestResolvePodSpecPathFallsBackToKind covers ResourceTemplates rendered by
// charts that predate podSpecPaths: the path comes from templatePaths plus the
// kind's built-in segment.
func TestResolvePodSpecPathFallsBackToKind(t *testing.T) {
	wrapped := v1.ResourceSpec{
		PrePaths:      []string{"spec"},
		TemplatePaths: []string{"template"},
	}
	assert.DeepEqual(t, ResolvePodSpecPath(&wrapped, common.DeploymentKind, "containers"),
		[]string{"spec", "template", "spec", "containers"})

	inline := v1.ResourceSpec{
		PrePaths:      []string{"spec", "services", "role0"},
		TemplatePaths: []string{"extraPodSpec"},
	}
	assert.DeepEqual(t, ResolvePodSpecPath(&inline, common.InferaDeploymentKind, "containers"),
		[]string{"spec", "services", "role0", "extraPodSpec", "containers"})
}

// TestResolvePodSpecPathDoesNotAlias pins that repeated calls cannot write
// through each other's backing array.
func TestResolvePodSpecPathDoesNotAlias(t *testing.T) {
	spec := v1.ResourceSpec{
		PrePaths:     []string{"spec"},
		PodSpecPaths: []string{"template", "spec"},
	}
	volumes := ResolvePodSpecPath(&spec, common.DeploymentKind, "volumes")
	containers := ResolvePodSpecPath(&spec, common.DeploymentKind, "containers")
	assert.DeepEqual(t, volumes, []string{"spec", "template", "spec", "volumes"})
	assert.DeepEqual(t, containers, []string{"spec", "template", "spec", "containers"})
	assert.DeepEqual(t, spec.PodSpecPaths, []string{"template", "spec"})
}

// chartResourceTemplatePath is the shipped ResourceTemplate data, relative to
// this package. It is production input to ResolvePodSpecPath, not a fixture.
const chartResourceTemplatePath = "../../../charts/primus-safe-cr/templates/resource_template/resource_template.yaml"

// helmActionRE matches the Helm actions in the chart. Only metadata
// annotations use them, so replacing each with a literal leaves parseable YAML.
var helmActionRE = regexp.MustCompile(`{{[^}]*}}`)

// loadChartResourceTemplates parses the shipped ResourceTemplates.
func loadChartResourceTemplates(t *testing.T) []v1.ResourceTemplate {
	t.Helper()
	raw, err := os.ReadFile(chartResourceTemplatePath)
	assert.NilError(t, err)
	rendered := helmActionRE.ReplaceAllString(string(raw), "placeholder")

	var templates []v1.ResourceTemplate
	for _, doc := range strings.Split(rendered, "\n---\n") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var rt v1.ResourceTemplate
		assert.NilError(t, yaml.Unmarshal([]byte(doc), &rt))
		if rt.Kind != "ResourceTemplate" {
			continue
		}
		templates = append(templates, rt)
	}
	assert.Assert(t, len(templates) > 0)
	return templates
}

// TestShippedResourceTemplatesDeclarePodSpecPaths validates the chart, which is
// the production copy of the pod spec locations and is not otherwise covered:
// job-manager's fixtures are a hand-maintained parallel copy, so nothing stops
// the two from drifting.
//
// Every resourceSpec must declare podSpecPaths - a template added without them
// falls back to PodSpecSegment silently - and the declaration must resolve to
// the same path as that fallback, for the CR kind the readers pass and for
// every SaFE workload kind the writers pass. A disagreement is the failure this
// whole path exists to prevent: readers look where writers never wrote, drift
// detection reports "unchanged", and spec updates are dropped without an error.
func TestShippedResourceTemplatesDeclarePodSpecPaths(t *testing.T) {
	checked := 0
	for _, rt := range loadChartResourceTemplates(t) {
		if len(rt.Spec.ResourceSpecs) == 0 {
			// Pod and Event carry no pod spec of their own.
			continue
		}
		kinds := []string{rt.Spec.GroupVersionKind.Kind}
		if annotation := rt.Annotations[v1.WorkloadKindLabel]; annotation != "" {
			for _, k := range strings.Split(annotation, ",") {
				if k = strings.TrimSpace(k); k != "" {
					kinds = append(kinds, k)
				}
			}
		}

		for i := range rt.Spec.ResourceSpecs {
			spec := &rt.Spec.ResourceSpecs[i]
			t.Run(fmt.Sprintf("%s/%d", rt.Name, i), func(t *testing.T) {
				assert.Assert(t, len(spec.PodSpecPaths) > 0, "resourceSpec declares no podSpecPaths")
				for _, kind := range kinds {
					assert.DeepEqual(t, ResolvePodSpecPath(spec, kind, "containers"),
						BuildPodSpecPath(spec.TemplatePath(), PodSpecSegment(kind), "containers"))
				}
				checked++
			})
		}
	}
	// The chart ships more than a couple of templates; a parse that quietly
	// produced nothing must not read as a pass.
	assert.Assert(t, checked > 10)
}

// Idle roles are read from a comma-separated annotation; blanks and spaces are
// ignored, and an absent annotation names no role.
func TestGetInferaIdleRoles(t *testing.T) {
	w := &v1.Workload{}
	assert.Equal(t, len(GetInferaIdleRoles(w)), 0)
	assert.Equal(t, IsInferaIdleRole(w, common.DynamoRoleDecode), false)

	v1.SetAnnotation(w, v1.InferaIdleRolesAnnotation, " prefill , ,decode")
	assert.DeepEqual(t, GetInferaIdleRoles(w), []string{"prefill", "decode"})
	assert.Equal(t, IsInferaIdleRole(w, common.DynamoRoleDecode), true)
	assert.Equal(t, IsInferaIdleRole(w, common.DynamoRoleWorker), false)
}

// TestGetPodLimitList verifies that EphemeralStorageLimit replaces only the
// ephemeral-storage entry of the pod limits, and that without it the limits
// equal the requests.
func TestGetPodLimitList(t *testing.T) {
	res := &v1.WorkloadResource{Replica: 1, CPU: "4", Memory: "16Gi", EphemeralStorage: "20Gi"}
	requests, err := GetPodResourceList(res)
	assert.NilError(t, err)
	limits, err := GetPodLimitList(res)
	assert.NilError(t, err)
	assert.Assert(t, quantity.Equal(requests, limits))

	res.EphemeralStorageLimit = "100Gi"
	limits, err = GetPodLimitList(res)
	assert.NilError(t, err)
	got := limits[corev1.ResourceEphemeralStorage]
	assert.Equal(t, got.Cmp(resource.MustParse("100Gi")), 0)
	got = limits[corev1.ResourceCPU]
	assert.Equal(t, got.Cmp(resource.MustParse("4")), 0)
	got = limits[corev1.ResourceMemory]
	assert.Equal(t, got.Cmp(resource.MustParse("16Gi")), 0)
	requests, err = GetPodResourceList(res)
	assert.NilError(t, err)
	got = requests[corev1.ResourceEphemeralStorage]
	assert.Equal(t, got.Cmp(resource.MustParse("20Gi")), 0)

	res.EphemeralStorageLimit = "lots"
	_, err = GetPodLimitList(res)
	assert.Assert(t, err != nil)
}

// Excluded nodes are a required NotIn term of the gang PodTemplate unless the workload asks for
// preferred affinity, in which case no required term is built for them.
func TestExternalGangNodeSelectorTermsExcludedNodes(t *testing.T) {
	hostnameTerms := func(w *v1.Workload) []string {
		var got []string
		for _, rawTerm := range ExternalGangNodeSelectorTerms(w) {
			exprs, _ := rawTerm.(map[string]interface{})["matchExpressions"].([]interface{})
			for _, e := range exprs {
				m := e.(map[string]interface{})
				if m["key"] == v1.K8sHostName {
					got = append(got, fmt.Sprintf("%v %v", m["operator"], m["values"]))
				}
			}
		}
		return got
	}
	// The constraint is ANDed into each of the two ORed workspace terms (current and legacy label key).
	bothWorkspaceTerms := []string{"NotIn [node-a node-b]", "NotIn [node-a node-b]"}
	tests := []struct {
		name     string
		affinity string // empty: annotation absent
		labels   map[string]string
		want     []string
	}{
		{name: "annotation absent", labels: map[string]string{common.ExcludedNodes: "node-a node-b"},
			want: bothWorkspaceTerms},
		{name: "required", affinity: common.NodesAffinityRequired,
			labels: map[string]string{common.ExcludedNodes: "node-a node-b"},
			want:   bothWorkspaceTerms},
		{name: "preferred", affinity: common.NodesAffinityPreferred,
			labels: map[string]string{common.ExcludedNodes: "node-a node-b"}},
		{name: "preferred with specified nodes adds no hostname term", affinity: common.NodesAffinityPreferred,
			labels: map[string]string{common.SpecifiedNodes: "node-c", common.ExcludedNodes: "node-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
			w.Spec.Workspace = "ws-1"
			w.Spec.CustomerLabels = tt.labels
			if tt.affinity != "" {
				v1.SetAnnotation(w, v1.NodesAffinityAnnotation, tt.affinity)
			}
			assert.DeepEqual(t, hostnameTerms(w), tt.want)
		})
	}
}

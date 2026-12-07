/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/spf13/viper"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	safecrypto "github.com/AMD-AIG-AIMA/SAFE/common/pkg/crypto"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

func checkResources(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, template *v1.ResourceSpec, replica, id int) {
	path := append(template.PrePaths, template.ReplicasPaths...)
	if replica > 0 && len(template.ReplicasPaths) > 0 {
		objReplica, found, err := jobutils.NestedInt64(obj.Object, path)
		assert.Equal(t, found, true)
		assert.NilError(t, err)
		assert.Equal(t, objReplica, int64(replica))
		if workload.SpecKind() == common.JobKind {
			path = append(template.PrePaths, template.MinReplicasPaths...)
			objReplica, found, err = jobutils.NestedInt64(obj.Object, path)
			assert.Equal(t, found, true)
			assert.NilError(t, err)
			assert.Equal(t, objReplica, int64(replica))
		} else if commonworkload.IsRayJob(workload) {
			path = append(template.PrePaths, template.MinReplicasPaths...)
			objReplica, found, err = jobutils.NestedInt64(obj.Object, path)
			assert.Equal(t, found, true)
			assert.Equal(t, objReplica, int64(replica))

			path = append(template.PrePaths, template.MaxReplicasPaths...)
			objReplica, found, err = jobutils.NestedInt64(obj.Object, path)
			assert.Equal(t, found, true)
			assert.Equal(t, objReplica, int64(replica))
		}
	}

	path = commonworkload.ResolvePodSpecPath(template, workload.SpecKind(), "containers")
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	container := containers[0].(map[string]interface{})
	resources := container["resources"].(map[string]interface{})
	limits, ok := resources["limits"].(map[string]interface{})
	assert.Equal(t, ok, true)
	assert.Equal(t, limits["cpu"], workload.Spec.Resources[id].CPU)
	assert.Equal(t, limits["memory"], workload.Spec.Resources[id].Memory)
	assert.Equal(t, limits["ephemeral-storage"], workload.Spec.Resources[id].EphemeralStorage)
	if workload.Spec.Resources[id].GPU != "" {
		assert.Equal(t, limits[common.AmdGpu], workload.Spec.Resources[id].GPU)
		if replica > 1 {
			assert.Equal(t, limits[commonconfig.GetRdmaName()], "1k")
		}
	}
}

func checkRaySubmitterPod(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload) {
	val, found, err := jobutils.NestedString(obj.Object, []string{"spec", "entrypoint"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, val, "exec "+Launcher+fmt.Sprintf(" '%s'", workload.GetEnv(common.RayJobEntrypoint)))

	path := []string{"spec", "submitterPodTemplate", "spec", "containers"}
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(containers), 1)

	container := containers[0].(map[string]interface{})
	resources := container["resources"].(map[string]interface{})
	limits, ok := resources["limits"].(map[string]interface{})
	assert.Equal(t, ok, true)
	assert.Equal(t, limits["cpu"].(string), common.RayJobSubmitterCpu)
	assert.Equal(t, limits["memory"].(string), common.RayJobSubmitterMemory)
}

func checkPorts(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, template *v1.ResourceSpec, id int) {
	containerPath := commonworkload.ResolvePodSpecPath(template, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(values) == 0, false)
	mainContainer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&values[0])
	assert.NilError(t, err)
	ports, found, err := jobutils.NestedSlice(mainContainer, []string{"ports"})
	assert.NilError(t, err)

	if workload.SpecKind() == common.PytorchJobKind {
		assert.Equal(t, len(ports) >= 1, true)
		portName := common.PytorchJobPortName
		findPort(t, ports, portName, int64(workload.Spec.JobPort))
	}

	if commonworkload.IsRayJob(workload) && id == 1 {
		assert.Equal(t, len(ports) >= 2, true)
		findPort(t, ports, "gcs-server", 6379)
		findPort(t, ports, "dashboard", 8265)
	}
	if commonworkload.IsMonarchMesh(workload) {
		n, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "port"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, n, int64(common.MonarchMeshPortNum))
	}
}

func findPort(t *testing.T, ports []interface{}, portName string, portValue int64) {
	hasFound := false
	for _, p := range ports {
		port := p.(map[string]interface{})
		val, ok := port["containerPort"]
		assert.Equal(t, ok, true)
		if val == portValue {
			hasFound = true
			name, ok := port["name"]
			if ok && portName != "" {
				assert.Equal(t, name, portName)
			}
			break
		}
	}
	assert.Equal(t, hasFound, true)
}

func checkEnvs(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec, id int) {
	envs := getEnvs(t, obj, workload, resourceSpec)
	for key, val := range workload.Spec.Env {
		ok := findEnv(envs, key, val)
		assert.Equal(t, ok, true)
	}
	gpu := workload.Spec.Resources[id].GPU
	if gpu != "" {
		ok := findEnv(envs, "GPUS_PER_NODE", gpu)
		assert.Equal(t, ok, true)
	}
	ok := findEnv(envs, "HANG_CHECK_INTERVAL", "")
	assert.Equal(t, ok, false)
	ok = findEnv(envs, "WORKLOAD_ID", workload.Name)
	assert.Equal(t, ok, true)
}

func findEnv(envs []interface{}, name, val string) bool {
	for _, env := range envs {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&env)
		if err != nil {
			continue
		}
		name2, ok := obj["name"]
		if !ok {
			continue
		}
		if name != name2 {
			continue
		}
		val2, ok := obj["value"]
		if val != val2 {
			continue
		}
		return true
	}
	return false
}

func findEnvFieldRef(envs []interface{}, name, fieldPath string) bool {
	for _, env := range envs {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&env)
		if err != nil {
			continue
		}
		name2, ok := obj["name"]
		if !ok || name != name2 {
			continue
		}
		fieldPath2, found, err := jobutils.NestedString(obj, []string{"valueFrom", "fieldRef", "fieldPath"})
		if err != nil || !found {
			continue
		}
		return fieldPath2 == fieldPath
	}
	return false
}

func checkVolumeMounts(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	containerPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(values) == 0, false)
	mainContainer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&values[0])
	assert.NilError(t, err)

	volumeMounts, found, err := jobutils.NestedSlice(mainContainer, []string{"volumeMounts"})
	assert.NilError(t, err)

	if obj.GetKind() == common.PytorchJobKind {
		volumeMount := findVolumeMount(volumeMounts, SharedMemoryVolume)
		assert.Equal(t, volumeMount != nil, true)
	}

	volumeMount := findVolumeMount(volumeMounts, v1.GenFullVolumeId(v1.PFS, 1))
	assert.Equal(t, volumeMount != nil, true)
	path, ok := volumeMount["mountPath"]
	assert.Equal(t, ok, true)
	assert.Equal(t, path, "/ceph")
	_, ok = volumeMount["subPath"]
	assert.Equal(t, ok, false)

	volumeMount = findVolumeMount(volumeMounts, v1.GenFullVolumeId(v1.HOSTPATH, 2))
	assert.Equal(t, volumeMount != nil, true)
	path, ok = volumeMount["mountPath"]
	assert.Equal(t, ok, true)
	assert.Equal(t, path, "/data")
	_, ok = volumeMount["subPath"]
	assert.Equal(t, ok, false)
}

func findVolumeMount(volumeMounts []interface{}, name string) map[string]interface{} {
	for i := range volumeMounts {
		volumeMount := volumeMounts[i].(map[string]interface{})
		name2, ok := volumeMount["name"]
		if !ok {
			continue
		}
		if name == name2 {
			return volumeMount
		}
	}
	return nil
}

func checkVolumes(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec, id int) {
	volumesPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "volumes")

	volumes, found, err := jobutils.NestedSlice(obj.Object, volumesPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)

	if workload.SpecKind() == common.PytorchJobKind {
		volume := findVolume(volumes, SharedMemoryVolume)
		assert.Equal(t, volume != nil, true)
		emptyDir, ok := volume["emptyDir"]
		assert.Equal(t, ok, true)
		sizeLimit, ok := emptyDir.(map[string]interface{})["sizeLimit"]
		assert.Equal(t, ok, true)
		assert.Equal(t, sizeLimit.(string), workload.Spec.Resources[id].SharedMemory)
	}

	volumeName := v1.GenFullVolumeId(v1.PFS, 1)
	volume := findVolume(volumes, volumeName)
	assert.Equal(t, volume != nil, true)
	persistentVolumeObj, ok := volume["persistentVolumeClaim"]
	assert.Equal(t, ok, true)
	claimName, ok := persistentVolumeObj.(map[string]interface{})["claimName"]
	assert.Equal(t, ok, true)
	assert.Equal(t, claimName.(string), volumeName)

	volume = findVolume(volumes, v1.GenFullVolumeId(v1.HOSTPATH, 2))
	assert.Equal(t, volume != nil, true)
	hostPathObj, ok := volume["hostPath"]
	assert.Equal(t, ok, true)
	path, ok := hostPathObj.(map[string]interface{})["path"]
	assert.Equal(t, ok, true)
	assert.Equal(t, path.(string), "/apps")
}

func findVolume(volumes []interface{}, name string) map[string]interface{} {
	for i := range volumes {
		volume := volumes[i].(map[string]interface{})
		name2, ok := volume["name"]
		if !ok {
			continue
		}
		if name == name2 {
			return volume
		}
	}
	return nil
}

// checkSandboxTemplateCleaned verifies that cleanSandboxPodTemplate correctly removed
// hostPath, PVC, emptyDir(Memory) volumes and their mounts, as well as nodeSelector.
func checkSandboxTemplateCleaned(t *testing.T, obj *unstructured.Unstructured, resourceSpec *v1.ResourceSpec) {
	specPath := append(resourceSpec.TemplatePath(), "spec")
	volumesPath := append(append([]string{}, specPath...), "volumes")
	volumes, _, err := jobutils.NestedSlice(obj.Object, volumesPath)
	assert.NilError(t, err)

	// Template-origin volumes that should be removed
	assert.Equal(t, findVolume(volumes, "dshm") == nil, true)
	assert.Equal(t, findVolume(volumes, "shared-nfs") == nil, true)
	assert.Equal(t, findVolume(volumes, "hyperloom") == nil, true)
	// Retained: plain emptyDir and workload-constructed shared-memory
	assert.Equal(t, findVolume(volumes, "envd-bin") != nil, true)
	assert.Equal(t, findVolume(volumes, SharedMemoryVolume) != nil, true)

	containersPath := append(append([]string{}, specPath...), "containers")
	containers, _, err := jobutils.NestedSlice(obj.Object, containersPath)
	assert.NilError(t, err)
	assert.Equal(t, len(containers) > 0, true)
	mounts := containers[0].(map[string]interface{})["volumeMounts"].([]interface{})

	assert.Equal(t, findVolumeMount(mounts, "dshm") == nil, true)
	assert.Equal(t, findVolumeMount(mounts, "shared-nfs") == nil, true)
	assert.Equal(t, findVolumeMount(mounts, "hyperloom") == nil, true)
	assert.Equal(t, findVolumeMount(mounts, "envd-bin") != nil, true)
	assert.Equal(t, findVolumeMount(mounts, SharedMemoryVolume) != nil, true)

	// nodeSelector should be removed
	nodeSelectorPath := append(append([]string{}, specPath...), "nodeSelector")
	_, found, _ := unstructured.NestedMap(obj.Object, nodeSelectorPath...)
	assert.Equal(t, found, false)
}

func checkRequiredNodeSelectorTerms(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	nodeSelectorPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "affinity", "nodeAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")

	affinities, found, err := jobutils.NestedSlice(obj.Object, nodeSelectorPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(affinities), 1)
	affinity := affinities[0].(map[string]interface{})
	matchExpressionObj, ok := affinity["matchExpressions"]
	assert.Equal(t, ok, true)
	matchExpressionsSlice := matchExpressionObj.([]interface{})

	id := 0
	if workload.Spec.Workspace != "" && workload.Spec.Workspace != corev1.NamespaceDefault {
		matchExpression := matchExpressionsSlice[0].(map[string]interface{})
		key, ok := matchExpression["key"]
		assert.Equal(t, ok, true)
		assert.Equal(t, key, v1.WorkspaceIdLabel)
		values, ok := matchExpression["values"]
		assert.Equal(t, ok, true)
		valuesSlice := values.([]interface{})
		assert.Equal(t, len(valuesSlice), 1)
		assert.Equal(t, valuesSlice[0].(string), workload.Spec.Workspace)
		id++
	}

	for ; id < len(matchExpressionsSlice); id++ {
		matchExpression := matchExpressionsSlice[id].(map[string]interface{})
		key, ok := matchExpression["key"]
		assert.Equal(t, ok, true)
		val, ok := workload.Spec.CustomerLabels[key.(string)]
		assert.Equal(t, ok, true)
		values, ok := matchExpression["values"]
		assert.Equal(t, ok, true)
		valuesSlice := values.([]interface{})
		assert.Equal(t, len(valuesSlice), 1)
		assert.Equal(t, valuesSlice[0].(string) == val, true)
	}
}

func checkPreferredNodeSelectorTerms(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	nodeSelectorPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "affinity", "nodeAffinity",
		"preferredDuringSchedulingIgnoredDuringExecution")

	preferenceSlice, found, err := jobutils.NestedSlice(obj.Object, nodeSelectorPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(preferenceSlice), 1)
	preferenceMap := preferenceSlice[0].(map[string]interface{})
	preference, ok := preferenceMap["preference"]
	assert.Equal(t, ok, true)
	matchExpressionObj, ok := preference.(map[string]interface{})["matchExpressions"]
	assert.Equal(t, ok, true)
	matchExpressionsSlice := matchExpressionObj.([]interface{})
	count := v1.GetWorkloadDispatchCnt(workload)
	assert.Equal(t, count > 0, true)
	assert.Equal(t, len(matchExpressionsSlice), 1)

	matchExpression := matchExpressionsSlice[0].(map[string]interface{})
	key, ok := matchExpression["key"]
	assert.Equal(t, ok, true)
	assert.Equal(t, key, v1.K8sHostName)
	values, ok := matchExpression["values"]
	assert.Equal(t, ok, true)
	valuesSlice := values.([]interface{})
	assert.Equal(t, len(valuesSlice), len(workload.Status.Nodes[count-1]))
	for i, val := range valuesSlice {
		assert.Equal(t, val.(string) == workload.Status.Nodes[count-1][i], true)
	}
}

func checkPodAntiAffinity(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	podAntiAffinityPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "affinity", "podAntiAffinity",
		"requiredDuringSchedulingIgnoredDuringExecution")

	antiAffinities, found, err := jobutils.NestedSlice(obj.Object, podAntiAffinityPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(antiAffinities), 1)

	antiAffinity := antiAffinities[0].(map[string]interface{})
	topologyKey, ok := antiAffinity["topologyKey"]
	assert.Equal(t, ok, true)
	assert.Equal(t, topologyKey, "kubernetes.io/hostname")

	labelSelectorObj, ok := antiAffinity["labelSelector"]
	assert.Equal(t, ok, true)
	labelSelector, ok := labelSelectorObj.(map[string]interface{})
	assert.Equal(t, ok, true)
	matchLabelsObj, ok := labelSelector["matchLabels"]
	assert.Equal(t, ok, true)
	matchLabels, ok := matchLabelsObj.(map[string]interface{})
	assert.Equal(t, ok, true)
	assert.Equal(t, matchLabels[v1.WorkloadIdLabel], workload.Name)
}

func TestUpdateMonarchMeshAddsFinalizer(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{},
	}}

	assert.NilError(t, updateMonarchMesh(obj, &v1.Workload{}))
	assert.Equal(t, len(obj.GetFinalizers()), 1)
	assert.Equal(t, obj.GetFinalizers()[0], v1.MonarchMeshFinalizer)
}

func checkImage(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec, id int) {
	containerPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(values) == 0, false)
	mainContainer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&values[0])
	assert.NilError(t, err)

	if id < len(workload.Spec.Images) {
		image, found, err := jobutils.NestedString(mainContainer, []string{"image"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, image, workload.Spec.Images[id])
	}
}

func checkHostNetwork(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec, id int) {
	path := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "hostNetwork")

	isHostNetWork, found, err := jobutils.NestedBool(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, isHostNetWork, commonworkload.IsEnabledHostNetwork(workload, id))
}

func checkHostPid(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	path := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "hostPID")

	resp, found, err := jobutils.NestedBool(obj.Object, path)
	assert.NilError(t, err)
	if v1.GetOpsJobType(workload) == string(v1.OpsJobPreflightType) {
		assert.Equal(t, found, true)
		assert.Equal(t, resp, true)
	} else {
		assert.Equal(t, found, false)
		assert.Equal(t, resp, false)
	}
}

func checkLabels(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec, id int) {
	rootPath := append(resourceSpec.PrePaths, resourceSpec.TemplatePaths...)
	path := append(rootPath, "metadata", "labels")

	labels, found, err := jobutils.NestedMap(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, labels[v1.K8sObjectIdLabel].(string), workload.Name)

	path = append(rootPath, "metadata", "annotations")
	annotations, found, err := jobutils.NestedMap(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, annotations[v1.UserNameAnnotation].(string), v1.GetUserName(workload))
	assert.Equal(t, annotations["key"].(string), "val")
	assert.Equal(t, annotations[v1.ResourceIdAnnotation].(string), strconv.Itoa(id))
}

func checkSelector(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload) {
	path := []string{"spec", "selector", "matchLabels"}
	labels, found, err := jobutils.NestedMap(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, labels[v1.K8sObjectIdLabel].(string), workload.Name)
}

func checkStrategy(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload) {
	path := []string{"spec", "strategy", "rollingUpdate"}
	labels, found, err := jobutils.NestedMap(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, labels["maxSurge"].(string), workload.Spec.Service.Extends["maxSurge"])
	assert.Equal(t, labels["maxUnavailable"].(string), workload.Spec.Service.Extends["maxUnavailable"])
}

func checkTolerations(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	path := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "tolerations")

	tolerations, found, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	if workload.Spec.IsTolerateAll {
		assert.Equal(t, found, true)
		assert.Equal(t, len(tolerations), 1)
		toleration := tolerations[0].(map[string]interface{})
		assert.Equal(t, len(toleration), 1)
		op, ok := toleration["operator"]
		assert.Equal(t, ok, true)
		assert.Equal(t, op, "Exists")
	} else if v1.IsRetryingOnOriginal(workload) {
		assert.Equal(t, found, true)
		assert.Equal(t, len(tolerations), 1)
		toleration := tolerations[0].(map[string]interface{})
		assert.Equal(t, len(toleration), 3)
		key, ok := toleration["key"]
		assert.Equal(t, ok, true)
		assert.Equal(t, key, commonfaults.GenerateTaintKey(v1.StickyNodesMonitorId))
		op, ok := toleration["operator"]
		assert.Equal(t, ok, true)
		assert.Equal(t, op, "Equal")
		val, ok := toleration["value"]
		assert.Equal(t, ok, true)
		assert.Equal(t, val, workload.Name)
	} else {
		assert.Equal(t, found, false)
	}
}

func checkPriorityClass(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	path := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "priorityClassName")
	priorityClassName, found, err := jobutils.NestedString(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, priorityClassName, commonworkload.GeneratePriorityClass(workload))
}

func checkSecurityContext(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, template *v1.ResourceSpec) {
	containerPath := commonworkload.ResolvePodSpecPath(template, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(values) == 0, false)
	mainContainer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&values[0])
	assert.NilError(t, err)

	securityContext, found, err := jobutils.NestedMap(mainContainer, []string{"securityContext"})
	assert.NilError(t, err)
	privileged, ok := securityContext["privileged"]
	if v1.GetOpsJobType(workload) == string(v1.OpsJobPreflightType) || commonworkload.IsCICD(workload) {
		assert.Equal(t, ok, true)
		assert.Equal(t, privileged.(bool), true)
		_, ok := securityContext["capabilities"]
		assert.Equal(t, ok, false)
	} else {
		assert.Equal(t, ok, false)
		obj2, ok := securityContext["capabilities"]
		assert.Equal(t, ok, true)
		capabilities, ok := obj2.(map[string]interface{})
		assert.Equal(t, ok, true)
		obj2, ok = capabilities["add"]
		assert.Equal(t, ok, true)
		add, ok := obj2.([]interface{})
		assert.Equal(t, len(add) > 0, true)
	}
}

func checkImageSecrets(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) {
	secretPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "imagePullSecrets")

	secrets, found, err := jobutils.NestedSlice(obj.Object, secretPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(secrets), 1)

	secret := secrets[0]
	assert.Equal(t, secret != nil, true)
	name, ok := secret.(map[string]interface{})["name"]
	assert.Equal(t, ok, true)
	assert.Equal(t, name, "test-image")
}

func getEnvs(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) []interface{} {
	containerPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, len(values) == 0, false)

	mainContainer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&values[0])
	assert.NilError(t, err)
	envs, found, err := jobutils.NestedSlice(mainContainer, []string{"env"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	return envs
}

func getContainer(obj *unstructured.Unstructured, name string, workload *v1.Workload, resourceSpec *v1.ResourceSpec) map[string]interface{} {
	containerPath := commonworkload.ResolvePodSpecPath(resourceSpec, workload.SpecKind(), "containers")

	values, found, err := jobutils.NestedSlice(obj.Object, containerPath)
	if err != nil || !found {
		return nil
	}

	for _, val := range values {
		container, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&val)
		if err != nil {
			return nil
		}
		_, ok := container["name"]
		if ok {
			if container["name"] == name {
				return container
			}
		}
	}
	return nil
}

func TestModifyPodAntiAffinity(t *testing.T) {
	tests := []struct {
		name           string
		existingTerms  []interface{}
		workloadName   string
		expectedCount  int
		expectedLabels map[string]interface{}
	}{
		{
			name:          "add anti-affinity to empty object",
			existingTerms: nil,
			workloadName:  "test-workload",
			expectedCount: 1,
			expectedLabels: map[string]interface{}{
				v1.WorkloadIdLabel: "test-workload",
			},
		},
		{
			name: "append anti-affinity to existing terms",
			existingTerms: []interface{}{
				map[string]interface{}{
					"labelSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"existing-label": "existing-value",
						},
					},
					"topologyKey": "kubernetes.io/hostname",
				},
			},
			workloadName:  "new-workload",
			expectedCount: 2,
			expectedLabels: map[string]interface{}{
				v1.WorkloadIdLabel: "new-workload",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]interface{}{},
			}
			path := []string{"spec", "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution"}

			if tt.existingTerms != nil {
				err := unstructured.SetNestedSlice(obj.Object, tt.existingTerms, path...)
				assert.NilError(t, err)
			}

			workload := &v1.Workload{}
			workload.Name = tt.workloadName

			err := modifyPodAntiAffinity(obj, workload, path)
			assert.NilError(t, err)

			terms, found, err := jobutils.NestedSlice(obj.Object, path)
			assert.NilError(t, err)
			assert.Equal(t, found, true)
			assert.Equal(t, len(terms), tt.expectedCount)

			// Check the last term (newly added)
			lastTerm := terms[len(terms)-1].(map[string]interface{})
			topologyKey, ok := lastTerm["topologyKey"]
			assert.Equal(t, ok, true)
			assert.Equal(t, topologyKey, "kubernetes.io/hostname")

			labelSelector, ok := lastTerm["labelSelector"].(map[string]interface{})
			assert.Equal(t, ok, true)
			matchLabels, ok := labelSelector["matchLabels"].(map[string]interface{})
			assert.Equal(t, ok, true)
			assert.Equal(t, matchLabels[v1.WorkloadIdLabel], tt.expectedLabels[v1.WorkloadIdLabel])
		})
	}
}

func TestModifyServiceAccountName(t *testing.T) {
	tests := []struct {
		name        string
		opsJobType  string
		kind        string
		expectedSA  string
		shouldBeSet bool
	}{
		{
			name:        "CD job should set primus-safe service account",
			opsJobType:  string(v1.OpsJobCDType),
			expectedSA:  common.PrimusSafeName,
			shouldBeSet: true,
		},
		{
			name:        "Preflight job should not set service account",
			opsJobType:  string(v1.OpsJobPreflightType),
			shouldBeSet: false,
		},
		{
			name:        "Empty ops job type should not set service account",
			opsJobType:  "",
			shouldBeSet: false,
		},
		{
			name:        "GithubRunner should set github-runner service account",
			kind:        common.CICDGithubRunnerKind,
			expectedSA:  common.GithubRunnerServiceAccount,
			shouldBeSet: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"template": map[string]interface{}{
							"spec": map[string]interface{}{},
						},
					},
				},
			}

			workload := &v1.Workload{Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: tt.kind},
			}}
			if tt.opsJobType != "" {
				workload.Labels = map[string]string{
					v1.OpsJobTypeLabel: tt.opsJobType,
				}
			}

			path := []string{"spec", "template", "spec", "serviceAccountName"}
			err := modifyServiceAccountName(obj, workload, path)
			assert.NilError(t, err)

			sa, found, err := unstructured.NestedString(obj.Object, path...)
			assert.NilError(t, err)

			if tt.shouldBeSet {
				assert.Equal(t, found, true)
				assert.Equal(t, sa, tt.expectedSA)
			} else {
				assert.Equal(t, found, false)
			}
		})
	}
}

// TestModifyEnvFrom verifies that only general secrets marked asEnv become envFrom sources.
func TestModifyEnvFrom(t *testing.T) {
	workload := &v1.Workload{Spec: v1.WorkloadSpec{Secrets: []v1.SecretEntity{
		{Id: "wandb", Type: v1.SecretGeneral, AsEnv: true},
		{Id: "files", Type: v1.SecretGeneral},
		{Id: "pull", Type: v1.SecretImage, AsEnv: true},
	}}}
	container := map[string]interface{}{"name": "main"}
	modifyEnvFrom(container, workload)
	assert.DeepEqual(t, container["envFrom"], []interface{}{
		map[string]interface{}{"secretRef": map[string]interface{}{"name": "wandb"}},
	})

	plain := map[string]interface{}{"name": "main"}
	modifyEnvFrom(plain, &v1.Workload{Spec: v1.WorkloadSpec{Secrets: []v1.SecretEntity{{Id: "files", Type: v1.SecretGeneral}}}})
	_, found := plain["envFrom"]
	assert.Assert(t, !found, "workloads without asEnv keep their containers unchanged")

	// The sandbox signing key (a general secret named after the workload) stays out of envFrom.
	signing := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl-1"},
		Spec: v1.WorkloadSpec{Secrets: []v1.SecretEntity{
			{Id: "wl-1", Type: v1.SecretGeneral, AsEnv: true},
			{Id: "wandb", Type: v1.SecretGeneral, AsEnv: true},
		}},
	}
	withSigning := map[string]interface{}{"name": "main"}
	modifyEnvFrom(withSigning, signing)
	assert.DeepEqual(t, withSigning["envFrom"], []interface{}{
		map[string]interface{}{"secretRef": map[string]interface{}{"name": "wandb"}},
	})
}

func TestModifyHostPid(t *testing.T) {
	tests := []struct {
		name          string
		opsJobType    string
		expectHostPID bool
		expectHostIPC bool
	}{
		{
			name:          "Privileged job should set hostPID and hostIPC",
			opsJobType:    string(v1.OpsJobPreflightType),
			expectHostPID: true,
			expectHostIPC: true,
		},
		{
			name:          "None-Privileged job type should not set hostPID and hostIPC",
			opsJobType:    "",
			expectHostPID: false,
			expectHostIPC: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"template": map[string]interface{}{
							"spec": map[string]interface{}{},
						},
					},
				},
			}

			workload := &v1.Workload{}
			if tt.opsJobType != "" {
				workload.Labels = map[string]string{
					v1.OpsJobTypeLabel: tt.opsJobType,
				}
				if tt.opsJobType == string(v1.OpsJobPreflightType) {
					v1.SetAnnotation(workload, v1.WorkloadPrivilegedAnnotation, v1.TrueStr)
				}
			}

			resourceSpec := &v1.ResourceSpec{
				PrePaths:     []string{"spec"},
				PodSpecPaths: []string{"template", "spec"},
			}
			err := modifyHostPid(obj, workload, resourceSpec)
			assert.NilError(t, err)

			hostPID, foundPID, _ := jobutils.NestedBool(obj.Object, []string{"spec", "template", "spec", "hostPID"})
			hostIPC, foundIPC, _ := jobutils.NestedBool(obj.Object, []string{"spec", "template", "spec", "hostIPC"})
			if tt.expectHostPID {
				assert.Equal(t, foundPID, true)
				assert.Equal(t, hostPID, true)
			} else {
				assert.Equal(t, foundPID, false)
			}

			if tt.expectHostIPC {
				assert.Equal(t, foundIPC, true)
				assert.Equal(t, hostIPC, true)
			} else {
				assert.Equal(t, foundIPC, false)
			}
		})
	}
}

// buildFakeDGD constructs the unstructured DGD object the dispatcher's generic
// flow would produce: spec.services holds numRoles role-agnostic slots
// (role0..role(numRoles-1)), each carrying a placeholder pod template with a
// container named "main" containing one preexisting NCCL env var and a
// launcher-style command mimicking what buildCommands produces in production
// (`/bin/sh -c "exec /bin/sh /shared-data/launcher.sh <base64>"`). Real
// dispatcher runs would also leave a placeholder componentType=worker; tests
// rely on normalizeDynamoDGD to overwrite it per role.
func buildFakeDGD(numRoles int) *unstructured.Unstructured {
	services := map[string]interface{}{}
	for i := 0; i < numRoles; i++ {
		services["role"+strconv.Itoa(i)] = map[string]interface{}{
			"componentType":    "worker",
			"subComponentType": nil,
			"replicas":         int64(1),
			"extraPodSpec": map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"name":    "main",
						"image":   "test-image:latest",
						"command": buildLauncherCommand(defaultRoleEntry(i)),
						"env": []interface{}{
							map[string]interface{}{
								"name":  "NCCL_SOCKET_IFNAME",
								"value": "eno0",
							},
						},
					},
				},
			},
		}
	}
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "nvidia.com/v1alpha1",
			"kind":       "DynamoGraphDeployment",
			"metadata":   map[string]interface{}{"name": "test-dgd"},
			"spec": map[string]interface{}{
				"backendFramework": "sglang",
				"services":         services,
			},
		},
	}
}

// defaultRoleEntry returns the placeholder sglang entry script used by
// buildFakeDGD for slot index `i`. role0 mirrors the dynamo frontend and the
// remaining roles mirror dynamo.sglang worker entries. The strings are only
// used to verify the dispatcher's launcher-payload rewrite leaves user args
// intact while appending disaggregation flags where appropriate.
func defaultRoleEntry(i int) string {
	if i == 0 {
		return "python3 -m dynamo.frontend --http-port 8000"
	}
	return "python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1"
}

// buildLauncherCommand wraps `entry` exactly like dispatcher.buildCommands +
// buildEntryPoint produce for non-CICD launcher workloads:
// ["/bin/sh","-c","exec /bin/sh /shared-data/launcher.sh <base64(entry)>"].
func buildLauncherCommand(entry string) []interface{} {
	payload := stringutil.Base64Encode(entry)
	return []interface{}{
		"/bin/sh",
		"-c",
		"exec " + Launcher + " " + payload,
	}
}

// decodeLauncherEntry decodes the base64 launcher payload from a container's
// command slice and returns the original sglang entry string. Returns an
// empty string if cmd is not launcher-shaped.
func decodeLauncherEntry(cmd []interface{}) string {
	if len(cmd) < 3 {
		return ""
	}
	s, _ := cmd[2].(string)
	const marker = "/shared-data/launcher.sh"
	idx := strings.Index(s, marker)
	if idx < 0 {
		return ""
	}
	return stringutil.Base64Decode(strings.TrimSpace(s[idx+len(marker):]))
}

// mainContainerCommand pulls the command slice from the rewritten
// extraPodSpec.mainContainer at the given service key.
func mainContainerCommand(t *testing.T, obj *unstructured.Unstructured, svcKey string) []interface{} {
	t.Helper()
	main := getDynamoMainContainer(t, obj, svcKey)
	cmd, _ := main["command"].([]interface{})
	return cmd
}

// setFakeDGDCommand replaces the launcher payload on the "main" container of
// the given slot. Mutates obj.Object directly because the test fixture
// pre-conversion still keeps "main" inside extraPodSpec.containers and
// jobutils.NestedMap returns deep copies that would not propagate back.
func setFakeDGDCommand(t *testing.T, obj *unstructured.Unstructured, svcKey, entry string) {
	t.Helper()
	spec, ok := obj.Object["spec"].(map[string]interface{})
	assert.Equal(t, ok, true, "spec must be a map")
	services, ok := spec["services"].(map[string]interface{})
	assert.Equal(t, ok, true, "spec.services must be a map")
	slot, ok := services[svcKey].(map[string]interface{})
	assert.Equal(t, ok, true, "service %s must be a map", svcKey)
	extra, ok := slot["extraPodSpec"].(map[string]interface{})
	assert.Equal(t, ok, true, "extraPodSpec must be a map")
	containers, ok := extra["containers"].([]interface{})
	assert.Equal(t, ok, true, "extraPodSpec.containers must be a slice")
	for _, c := range containers {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name == "main" {
			m["command"] = buildLauncherCommand(entry)
			return
		}
	}
	t.Fatalf("main container not found in slot %s", svcKey)
}

// buildDynamoTestWorkload constructs a minimal SaFE Workload typed as
// DynamoDeployment with the given comma-separated service-roles. extra
// annotations (e.g. multinode-roles=worker) are merged in. Callers that need a
// non-default node/replica count set Resources[i].Replica after construction.
func buildDynamoTestWorkload(roles string, extraAnnotations map[string]string) *v1.Workload {
	annotations := map[string]string{
		v1.DynamoServiceRolesAnnotation: roles,
	}
	for k, v := range extraAnnotations {
		annotations[k] = v
	}
	// Resources count must equal the number of roles; values are placeholders
	// since normalizeDynamoDGD only reads annotation and len(Resources).
	roleList := []string{}
	for _, r := range splitNonEmpty(roles, ",") {
		roleList = append(roleList, r)
	}
	resources := make([]v1.WorkloadResource, len(roleList))
	for i := range resources {
		resources[i] = v1.WorkloadResource{Replica: 1, CPU: "1", Memory: "1Gi"}
	}
	return &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-dgd",
			Annotations: annotations,
		},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{
				Kind:    common.DynamoDeploymentKind,
				Version: common.DefaultVersion,
			},
			Resources: resources,
		},
	}
}

// splitNonEmpty splits sep-delimited strings and drops empty fragments.
func splitNonEmpty(s, sep string) []string {
	out := []string{}
	for _, p := range splitS(s, sep) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitS(s, sep string) []string {
	if s == "" {
		return nil
	}
	parts := []string{}
	cur := ""
	for _, c := range s {
		if string(c) == sep {
			parts = append(parts, cur)
			cur = ""
			continue
		}
		cur += string(c)
	}
	parts = append(parts, cur)
	return parts
}

// getDynamoService retrieves the rewritten DGD service map at
// spec.services[key]; fails the test if the key is missing.
func getDynamoService(t *testing.T, obj *unstructured.Unstructured, key string) map[string]interface{} {
	t.Helper()
	svc, found, err := jobutils.NestedMap(obj.Object, []string{"spec", "services", key})
	assert.NilError(t, err)
	assert.Equal(t, found, true, "service %s should be present", key)
	return svc
}

// getDynamoMainContainer returns the rewritten extraPodSpec.mainContainer for
// the given service key. Verifies the conversion from containers[0] also
// removed the original containers entry (or kept only sidecars).
func getDynamoMainContainer(t *testing.T, obj *unstructured.Unstructured, svcKey string) map[string]interface{} {
	t.Helper()
	main, found, err := jobutils.NestedMap(obj.Object,
		[]string{"spec", "services", svcKey, "extraPodSpec", "mainContainer"})
	assert.NilError(t, err)
	assert.Equal(t, found, true, "service %s mainContainer should exist", svcKey)
	return main
}

// TestNormalizeDynamoDGD_AggregatedMinimal covers the 2-resource shape
// `[Frontend, Worker]` produced by the default annotation inference. Asserts
// slot keys remain role0/role1 (NOT renamed — dispatcher reconcile relies
// on stable map keys), serviceName field tags the role, componentType is
// set, mainContainer conversion happens.
func TestNormalizeDynamoDGD_AggregatedMinimal(t *testing.T) {
	obj := buildFakeDGD(2)
	workload := buildDynamoTestWorkload("frontend,worker", nil)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	services, _, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	assert.NilError(t, err)
	assert.Equal(t, len(services), 2, "should have exactly role0 + role1")
	_, hasRole0 := services["role0"]
	assert.Equal(t, hasRole0, true, "role0 slot key must be preserved")
	_, hasRole1 := services["role1"]
	assert.Equal(t, hasRole1, true, "role1 slot key must be preserved")

	fe := getDynamoService(t, obj, "role0")
	assert.Equal(t, fe["componentType"], "Frontend")
	assert.Equal(t, fe["serviceName"], "Frontend")
	_, hasSubComp := fe["subComponentType"]
	assert.Equal(t, hasSubComp, false, "Frontend must not have subComponentType")

	feMain := getDynamoMainContainer(t, obj, "role0")
	assert.Equal(t, feMain["name"], "main")
	feExtra := fe["extraPodSpec"].(map[string]interface{})
	_, hasContainers := feExtra["containers"]
	assert.Equal(t, hasContainers, false, "containers should be removed after mainContainer conversion")

	wk := getDynamoService(t, obj, "role1")
	assert.Equal(t, wk["componentType"], "Main")
	assert.Equal(t, wk["serviceName"], "Worker")
	_, hasSubCompWk := wk["subComponentType"]
	assert.Equal(t, hasSubCompWk, false, "Worker must not have subComponentType")

	// Aggregated worker keeps its user-supplied entry verbatim; the
	// dispatcher must NOT inject sglang disaggregation flags here.
	wkEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, strings.Contains(wkEntry, "--disaggregation-mode"), false,
		"aggregated worker entry must not carry --disaggregation-mode")
	assert.Equal(t, strings.Contains(wkEntry, "--disaggregation-transfer-backend"), false,
		"aggregated worker entry must not carry --disaggregation-transfer-backend")
}

// TestNormalizeDynamoDGD_DisaggMinimal covers `[Frontend, PrefillWorker,
// DecodeWorker]` and verifies subComponentType + sglang disagg envs land on
// the right services with the right bootstrap port and transfer backend.
func TestNormalizeDynamoDGD_DisaggMinimal(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload("frontend,prefill,decode", nil)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	pf := getDynamoService(t, obj, "role1")
	assert.Equal(t, pf["componentType"], "Main")
	assert.Equal(t, pf["subComponentType"], "prefill")
	assert.Equal(t, pf["serviceName"], "PrefillWorker")

	// Prefill entry gets sglang disaggregation flags appended after the
	// user-supplied entry. dynamo.sglang parses argparse, not env vars, so
	// flags must reach the command line.
	pfEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, strings.HasPrefix(pfEntry,
		"python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1"), true,
		"user entry must be preserved at the head of the command")
	assert.Equal(t, strings.Contains(pfEntry, "--disaggregation-mode prefill"), true)
	assert.Equal(t, strings.Contains(pfEntry,
		"--disaggregation-transfer-backend "+common.DynamoKVBackendNixl), true)
	assert.Equal(t, strings.Contains(pfEntry,
		"--disaggregation-bootstrap-port "+strconv.Itoa(common.DynamoBootstrapPort)), true)

	dec := getDynamoService(t, obj, "role2")
	assert.Equal(t, dec["componentType"], "Main")
	assert.Equal(t, dec["subComponentType"], "decode")
	assert.Equal(t, dec["serviceName"], "DecodeWorker")

	decEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role2"))
	assert.Equal(t, strings.Contains(decEntry, "--disaggregation-mode decode"), true)
	assert.Equal(t, strings.Contains(decEntry,
		"--disaggregation-transfer-backend "+common.DynamoKVBackendNixl), true)

	// Frontend in disagg mode is still a normal Frontend (no disagg flags).
	feEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role0"))
	assert.Equal(t, strings.Contains(feEntry, "--disaggregation-mode"), false)
}

// TestNormalizeDynamoDGD_DisaggIdempotent verifies per-flag dedup: the user
// declared --disaggregation-mode and --disaggregation-bootstrap-port but left
// --disaggregation-transfer-backend out. The normalizer must keep the two
// user values verbatim and inject only the missing transfer-backend flag.
// dynamo.sglang's argparse rejects duplicated --disaggregation-* args, so
// duplication would crash the worker on startup.
func TestNormalizeDynamoDGD_DisaggIdempotent(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload("frontend,prefill,decode", nil)

	userEntry := "python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1 " +
		"--disaggregation-mode prefill --disaggregation-bootstrap-port 9999"
	setFakeDGDCommand(t, obj, "role1", userEntry)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	pfEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, strings.Contains(pfEntry, "--disaggregation-mode prefill"), true,
		"user-supplied --disaggregation-mode value must be preserved")
	assert.Equal(t, strings.Contains(pfEntry, "--disaggregation-bootstrap-port 9999"), true,
		"user-supplied --disaggregation-bootstrap-port value must be preserved")
	assert.Equal(t, strings.Contains(pfEntry,
		"--disaggregation-transfer-backend "+common.DynamoKVBackendNixl), true,
		"missing --disaggregation-transfer-backend must be injected with the default backend")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-mode"), 1,
		"dispatcher must not append a second --disaggregation-mode flag")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-bootstrap-port"), 1,
		"dispatcher must not append a second --disaggregation-bootstrap-port flag")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-transfer-backend"), 1,
		"dispatcher must not append a second --disaggregation-transfer-backend flag")
}

// TestNormalizeDynamoDGD_DisaggDedupeOnlyTransferBackend verifies that if the
// user supplied only --disaggregation-transfer-backend (non-default value),
// the dispatcher keeps that value verbatim and injects only the missing
// --disaggregation-mode and --disaggregation-bootstrap-port. Without per-flag
// dedup, the dispatcher would re-append --disaggregation-transfer-backend
// nixl, producing a duplicate that crashes dynamo.sglang's argparse.
func TestNormalizeDynamoDGD_DisaggDedupeOnlyTransferBackend(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload("frontend,prefill,decode", nil)

	userEntry := "python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1 " +
		"--disaggregation-transfer-backend " + common.DynamoKVBackendMooncake
	setFakeDGDCommand(t, obj, "role1", userEntry)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	pfEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-transfer-backend"), 1,
		"dispatcher must not append a second --disaggregation-transfer-backend flag")
	assert.Equal(t, strings.Contains(pfEntry,
		"--disaggregation-transfer-backend "+common.DynamoKVBackendMooncake), true,
		"user-supplied --disaggregation-transfer-backend value must be preserved")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-mode"), 1,
		"missing --disaggregation-mode must be injected exactly once")
	assert.Equal(t, strings.Contains(pfEntry, "--disaggregation-mode prefill"), true,
		"injected --disaggregation-mode must match the role (prefill)")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-bootstrap-port"), 1,
		"missing --disaggregation-bootstrap-port must be injected exactly once")
}

// TestNormalizeDynamoDGD_DisaggDedupeOnlyBootstrapPort verifies that if the
// user supplied only --disaggregation-bootstrap-port (non-default value),
// the dispatcher keeps that value verbatim and injects only the missing
// --disaggregation-mode and --disaggregation-transfer-backend. Without
// per-flag dedup the dispatcher would re-append --disaggregation-bootstrap-port
// with the SaFE convention port and crash dynamo.sglang's argparse.
func TestNormalizeDynamoDGD_DisaggDedupeOnlyBootstrapPort(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload("frontend,prefill,decode", nil)

	const userPort = "7777"
	userEntry := "python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1 " +
		"--disaggregation-bootstrap-port " + userPort
	setFakeDGDCommand(t, obj, "role2", userEntry)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	decEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role2"))
	assert.Equal(t, strings.Count(decEntry, "--disaggregation-bootstrap-port"), 1,
		"dispatcher must not append a second --disaggregation-bootstrap-port flag")
	assert.Equal(t, strings.Contains(decEntry, "--disaggregation-bootstrap-port "+userPort), true,
		"user-supplied --disaggregation-bootstrap-port value must be preserved")
	assert.Equal(t, strings.Count(decEntry, "--disaggregation-mode"), 1,
		"missing --disaggregation-mode must be injected exactly once")
	assert.Equal(t, strings.Contains(decEntry, "--disaggregation-mode decode"), true,
		"injected --disaggregation-mode must match the role (decode)")
	assert.Equal(t, strings.Count(decEntry, "--disaggregation-transfer-backend"), 1,
		"missing --disaggregation-transfer-backend must be injected exactly once")
}

// TestNormalizeDynamoDGD_DisaggDedupeAllUserProvided verifies the fully-
// overridden case: the user declared all three disagg flags. The dispatcher
// must not append anything (every flag count stays at 1, every user value
// is preserved verbatim).
func TestNormalizeDynamoDGD_DisaggDedupeAllUserProvided(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload("frontend,prefill,decode", nil)

	userEntry := "python3 -m dynamo.sglang --model-path /tmp/m --tp-size 1 " +
		"--disaggregation-mode prefill " +
		"--disaggregation-transfer-backend " + common.DynamoKVBackendMooncake + " " +
		"--disaggregation-bootstrap-port 5555"
	setFakeDGDCommand(t, obj, "role1", userEntry)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	pfEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, pfEntry, userEntry,
		"every disagg flag is user-supplied; dispatcher must not append anything")
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-mode"), 1)
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-transfer-backend"), 1)
	assert.Equal(t, strings.Count(pfEntry, "--disaggregation-bootstrap-port"), 1)
}

// TestNormalizeDynamoDGD_DisaggWithPlanner verifies the 4-resource shape
// `[Frontend, PrefillWorker, DecodeWorker, Planner]` and asserts the planner
// service gets componentType=Planner without disagg env contamination.
func TestNormalizeDynamoDGD_DisaggWithPlanner(t *testing.T) {
	obj := buildFakeDGD(4)
	workload := buildDynamoTestWorkload("frontend,prefill,decode,planner", nil)

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	services, _, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	assert.NilError(t, err)
	assert.Equal(t, len(services), 4)

	plan := getDynamoService(t, obj, "role3")
	assert.Equal(t, plan["componentType"], "Planner")
	assert.Equal(t, plan["serviceName"], "Planner")
	_, hasSubComp := plan["subComponentType"]
	assert.Equal(t, hasSubComp, false)

	planEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role3"))
	assert.Equal(t, strings.Contains(planEntry, "--disaggregation-mode"), false,
		"planner entry must not carry --disaggregation-mode")

	// Disagg pair still in place.
	pf := getDynamoService(t, obj, "role1")
	assert.Equal(t, pf["subComponentType"], "prefill")
	assert.Equal(t, pf["serviceName"], "PrefillWorker")
	dec := getDynamoService(t, obj, "role2")
	assert.Equal(t, dec["subComponentType"], "decode")
	assert.Equal(t, dec["serviceName"], "DecodeWorker")
}

// TestNormalizeDynamoDGD_MultiNodeTP verifies that a role listed in
// multinode-roles is lifted to LeaderWorkerSet topology: node count comes from
// Resources[i].Replica (numberOfNodes), replicas is forced to 1, and the
// sglang multi-node flags are injected. Roles not listed stay single-node.
func TestNormalizeDynamoDGD_MultiNodeTP(t *testing.T) {
	obj := buildFakeDGD(3)
	workload := buildDynamoTestWorkload(
		"frontend,prefill,decode",
		map[string]string{
			v1.DynamoMultinodeRolesAnnotation: "prefill",
		},
	)
	// prefill (index 1) is multinode: its Replica is the node count.
	workload.Spec.Resources[1].Replica = 2

	err := normalizeDynamoDGD(obj, workload)
	assert.NilError(t, err)

	pf := getDynamoService(t, obj, "role1")
	assert.Equal(t, pf["serviceName"], "PrefillWorker")
	mn, ok := pf["multinode"].(map[string]interface{})
	assert.Equal(t, ok, true, "PrefillWorker should have multinode block")
	assert.Equal(t, mn["numberOfNodes"], int64(2))
	assert.Equal(t, pf["replicas"], int64(1),
		"multinode role must force replicas=1 (one LWS group; node count in multinode)")
	pfEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role1"))
	assert.Equal(t, strings.Contains(pfEntry, "--nnodes 2"), true,
		"prefill multinode entry must carry --nnodes 2")
	assert.Equal(t, strings.Contains(pfEntry, "--node-rank $LWS_WORKER_INDEX"), true,
		"prefill multinode entry must carry --node-rank $LWS_WORKER_INDEX")
	assert.Equal(t, strings.Contains(pfEntry, "--dist-init-addr $LWS_LEADER_ADDRESS:5000"), true,
		"prefill multinode entry must carry --dist-init-addr $LWS_LEADER_ADDRESS:5000")

	dec := getDynamoService(t, obj, "role2")
	assert.Equal(t, dec["serviceName"], "DecodeWorker")
	_, hasMn := dec["multinode"]
	assert.Equal(t, hasMn, false, "DecodeWorker must remain single-node (not in multinode-roles)")
	decEntry := decodeLauncherEntry(mainContainerCommand(t, obj, "role2"))
	assert.Equal(t, strings.Contains(decEntry, "--nnodes"), false,
		"decode must not get multinode flags")

	fe := getDynamoService(t, obj, "role0")
	assert.Equal(t, fe["serviceName"], "Frontend")
	_, hasMnFe := fe["multinode"]
	assert.Equal(t, hasMnFe, false, "Frontend must remain single-node")
}

// TestBuildServiceSelector_DynamoUsesOperatorLabels verifies the dynamo
// special-case: K8s Service for a DynamoDeployment workload must select
// pods via nvidia.com/dynamo-graph-deployment-name (set by the Dynamo
// Operator) plus dynamo-component-type=Frontend to avoid routing user HTTP
// traffic to Worker / Planner pods.
func TestBuildServiceSelector_DynamoUsesOperatorLabels(t *testing.T) {
	workload := buildDynamoTestWorkload("frontend,worker", nil)
	specService := &v1.Service{Port: 8000}

	selector := buildServiceSelector(workload, specService)

	assert.Equal(t, selector[common.DynamoOperatorGraphDeploymentNameLabel], "test-dgd",
		"DGD pods select by nvidia.com/dynamo-graph-deployment-name=<workload name>")
	assert.Equal(t, selector[common.DynamoOperatorComponentTypeLabel], "Frontend",
		"only Frontend exposes the user HTTP port; other components must not be matched")
	_, hasK8sObjectId := selector[v1.K8sObjectIdLabel]
	assert.Equal(t, hasK8sObjectId, false,
		"primus-safe.k8s.object.id is on the DGD CR, not the pods — must not be in the selector")
}

// TestBuildServiceSelector_InferaSelectsRouterPods verifies an InferaDeployment
// Service selects the operator's router label instead of a role slot.
func TestBuildServiceSelector_InferaSelectsRouterPods(t *testing.T) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-idep",
			Annotations: map[string]string{v1.InferaServiceRolesAnnotation: "frontend,worker"},
		},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.InferaDeploymentKind, Version: common.DefaultVersion},
		},
	}
	specService := &v1.Service{Port: 8000, ExtraSelectors: map[string]string{
		common.InferaOperatorServiceLabel: "role0",
		"team":                            "a",
	}}

	selector := buildServiceSelector(workload, specService)

	assert.DeepEqual(t, selector, map[string]string{
		common.InferaOperatorDeploymentLabel: "test-idep",
		common.InferaOperatorRouterLabel:     "true",
		"team":                               "a",
	})
}

// TestBuildServiceSelector_NonDynamoKeepsK8sObjectIdLabel verifies the
// non-dynamo path is unchanged: pods inherit primus-safe.k8s.object.id from
// the dispatcher-managed template and the Service targets them by name.
func TestBuildServiceSelector_NonDynamoKeepsK8sObjectIdLabel(t *testing.T) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "pyt-job-1"},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: common.DefaultVersion},
		},
	}
	specService := &v1.Service{
		Port: 8000,
		ExtraSelectors: map[string]string{
			"primus-safe.amd.com/pytorch-role": "master",
		},
	}

	selector := buildServiceSelector(workload, specService)

	assert.Equal(t, selector[v1.K8sObjectIdLabel], "pyt-job-1",
		"non-dynamo path keeps the SaFE-managed K8sObjectIdLabel selector")
	assert.Equal(t, selector["primus-safe.amd.com/pytorch-role"], "master",
		"ExtraSelectors merge through to the final selector")
	_, hasDgdLabel := selector[common.DynamoOperatorGraphDeploymentNameLabel]
	assert.Equal(t, hasDgdLabel, false,
		"non-dynamo workloads must not get the dynamo-operator selector")
}

// --- merged from dispatcher_help_build_test.go ---

func TestEntrypointsEqual(t *testing.T) {
	assert.Equal(t, entrypointsEqual("same", "same"), true)
	assert.Equal(t, entrypointsEqual("a", "b"), false)
}

func TestBuildObjectLabels(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "w",
		Labels: map[string]string{"team": "x", v1.PrimusSafePrefix + "internal": "skip"},
	}}
	labels := buildObjectLabels(w)
	// User labels are carried, SaFE-internal labels are filtered out.
	assert.Equal(t, labels["team"], "x")
	_, hasInternal := labels[v1.PrimusSafePrefix+"internal"]
	assert.Equal(t, hasInternal, false)
}

func TestBuildObjectAnnotations(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "w",
		Annotations: map[string]string{"note": "hello", v1.PrimusSafePrefix + "x": "skip"},
	}}
	ann := buildObjectAnnotations(w)
	assert.Equal(t, ann["note"], "hello")
	_, hasInternal := ann[v1.PrimusSafePrefix+"x"]
	assert.Equal(t, hasInternal, false)
}

func TestBuildPodLabels(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", UID: "uid-1"}}
	labels := buildPodLabels(w)
	assert.Equal(t, labels[v1.K8sObjectIdLabel], "w")
	assert.Equal(t, labels[v1.WorkloadUidLabel], "uid-1")
}

func TestBuildPodAnnotations(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	ann := buildPodAnnotations(w, 0)
	assert.Equal(t, ann[v1.ResourceIdAnnotation], "0")
}

func TestBuildEnvironmentBasic(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Workspace = "ws"
	envs, err := buildEnvironment(w, nil, -1)
	assert.NilError(t, err)
	// Core env vars are always present (WORKLOAD_ID, WORKSPACE, etc).
	assert.Assert(t, len(envs) > 0)
}

func TestBuildEnvironmentGpuAndSupervised(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Workspace = "ws"
	w.Spec.IsSupervised = true
	w.Spec.Resources = []v1.WorkloadResource{{Replica: 1, GPU: "8", GPUName: "amd.com/gpu"}}
	envs, err := buildEnvironment(w, nil, 0)
	assert.NilError(t, err)
	// GPU + supervised paths add more env vars than the basic case.
	assert.Assert(t, len(envs) > 5)
}

// External pods have no kubelet log layout for the hang check to read, so supervision
// env is not rendered for them.
func TestBuildEnvironmentSkipsSupervisionForExternal(t *testing.T) {
	commonconfig.SetValue("workload.hang_check_interval", "1200")
	defer commonconfig.SetValue("workload.hang_check_interval", "")
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Workspace = "ws"
	w.Spec.IsSupervised = true
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "claim-1"}
	envs, err := buildEnvironment(w, nil, -1)
	assert.NilError(t, err)
	for _, raw := range envs {
		name := raw.(map[string]interface{})["name"]
		assert.Assert(t, name != "ENABLE_SUPERVISE" && name != "HANG_CHECK_INTERVAL",
			"external pod rendered %v", name)
	}
}

// --- merged from dispatcher_help_platform_key_test.go ---

func TestPlatformKeyForUser(t *testing.T) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-workload",
			Labels: map[string]string{
				v1.UserIdLabel: "user-1",
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation: "alice",
			},
		},
	}

	t.Run("db disabled", func(t *testing.T) {
		stubPlatformKeyDeps(t, func() bool { return false }, nil, nil)
		assert.Equal(t, "", platformKeyForUser(workload))
	})

	t.Run("empty user id", func(t *testing.T) {
		stubPlatformKeyDeps(t, func() bool { return true }, nil, nil)
		assert.Equal(t, "", platformKeyForUser(&v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}))
	})

	t.Run("db client unavailable", func(t *testing.T) {
		stubPlatformKeyDeps(t, func() bool { return true }, func() *dbclient.Client { return nil }, nil)
		assert.Equal(t, "", platformKeyForUser(workload))
	})

	t.Run("lookup error", func(t *testing.T) {
		stubPlatformKeyDeps(t,
			func() bool { return true },
			func() *dbclient.Client { return &dbclient.Client{} },
			func(context.Context, dbclient.Interface, string, string) (string, error) {
				return "", fmt.Errorf("lookup failed")
			})
		assert.Equal(t, "", platformKeyForUser(workload))
	})

	t.Run("success", func(t *testing.T) {
		stubPlatformKeyDeps(t,
			func() bool { return true },
			func() *dbclient.Client { return &dbclient.Client{} },
			func(_ context.Context, _ dbclient.Interface, userId, userName string) (string, error) {
				assert.Equal(t, "user-1", userId)
				assert.Equal(t, "alice", userName)
				return "platform-token-for-user", nil
			})
		assert.Equal(t, "platform-token-for-user", platformKeyForUser(workload))
	})
}

// stubPlatformKeyDeps replaces the DB reads used by platformKeyForUser and restores them after the test.
func stubPlatformKeyDeps(
	t *testing.T,
	enabled func() bool,
	client func() *dbclient.Client,
	lookup func(context.Context, dbclient.Interface, string, string) (string, error),
) {
	t.Helper()
	origEnabled, origClient, origLookup := platformDBEnabled, platformDBClient, platformKeyLookup
	if enabled != nil {
		platformDBEnabled = enabled
	}
	if client != nil {
		platformDBClient = client
	}
	if lookup != nil {
		platformKeyLookup = lookup
	}
	t.Cleanup(func() {
		platformDBEnabled, platformDBClient, platformKeyLookup = origEnabled, origClient, origLookup
	})
}

// stubPlatformKey overrides the platformKeyForUserFn seam for a test and
// restores it on cleanup. Assigning the package var is deterministic, unlike
// gomonkey patching of the cross-package apikey/db chain, which proved flaky
// when many tests patch it in a single package run.
func stubPlatformKey(t *testing.T, key string) {
	t.Helper()
	orig := platformKeyForUserFn
	platformKeyForUserFn = func(*v1.Workload) string { return key }
	t.Cleanup(func() { platformKeyForUserFn = orig })
}

func TestBuildEnvironment_InjectsUserIdAndApiKey(t *testing.T) {
	stubPlatformKey(t, "injected-user-api-key")

	// UnifiedJob workload satisfies the buildEnvironment gate
	// (IsCICD || UnifiedJobKind); it must get USER_ID + USER_APIKEY.
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "utd-multi-node-test",
			Labels: map[string]string{v1.UserIdLabel: "user-1"},
		},
	}
	workload.Spec.GroupVersionKind.Kind = common.UnifiedJobKind
	workload.Spec.Workspace = "ws"

	envs, err := buildEnvironment(workload, nil, -1)
	assert.NilError(t, err)
	assert.Equal(t, true, findEnv(envs, jobutils.UserIdEnv, "user-1"))
	assert.Equal(t, true, findEnv(envs, jobutils.UserApiKeyEnv, "injected-user-api-key"))
}

func TestUpdateCICDScaleSetEnvs_InjectsUserApiKey(t *testing.T) {
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Labels[v1.UserIdLabel] = "user-cicd"
	workload.Spec.Env[common.GithubConfigUrl] = "https://github.com/test/repo"
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "test-github-secret")
	v1.SetAnnotation(workload, v1.AdminControlPlaneAnnotation, "10.0.0.1")
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, "runner")
	v1.SetAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation, "injected-user-api-key")
	workload.Spec.Workspace = workspace.Name
	workload.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{
							"name": "runner",
							"env":  []interface{}{},
						},
					},
				},
			},
		},
	}}

	resourceSpec := jobutils.TestCICDScaleSetResourceTemplate.Spec.ResourceSpecs[0]
	err := updateCICDScaleSetEnvs(obj, workload, workspace, resourceSpec)
	assert.NilError(t, err)

	envs := getEnvs(t, obj, workload, &resourceSpec)
	assert.Equal(t, true, findEnv(envs, jobutils.UserApiKeyEnv, "injected-user-api-key"))
}

func TestUpdateCICDScaleSetEnvs_MissingEncryptedAPIKeyFails(t *testing.T) {
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Labels[v1.UserIdLabel] = "user-cicd"
	workload.Spec.Env[common.GithubConfigUrl] = "https://github.com/test/repo"
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "test-github-secret")
	v1.SetAnnotation(workload, v1.AdminControlPlaneAnnotation, "10.0.0.1")
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, "runner")
	v1.RemoveAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation)
	workload.Spec.Workspace = workspace.Name
	workload.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{
							"name": "runner",
							"env":  []interface{}{},
						},
					},
				},
			},
		},
	}}

	resourceSpec := jobutils.TestCICDScaleSetResourceTemplate.Spec.ResourceSpecs[0]
	err := updateCICDScaleSetEnvs(obj, workload, workspace, resourceSpec)
	assert.Assert(t, err != nil)
	assert.Assert(t, strings.Contains(err.Error(), "encrypted API key"))
}

// --- merged from dispatcher_help_pure_test.go ---

func TestBuildSecretVolume(t *testing.T) {
	vol := buildSecretVolume("my-secret").(map[string]interface{})
	assert.Equal(t, vol["name"], "my-secret")
	secret := vol["secret"].(map[string]interface{})
	assert.Equal(t, secret["secretName"], "my-secret")
}

func TestApplyInferaRoleFields(t *testing.T) {
	// Frontend -> server component, role removed.
	frontend := map[string]interface{}{"role": "old"}
	applyInferaRoleFields(frontend, common.DynamoRoleFrontend, "nixl", false)
	assert.Equal(t, frontend["componentType"], "server")
	_, hasRole := frontend["role"]
	assert.Equal(t, hasRole, false)

	// Worker -> worker component with mixed role.
	worker := map[string]interface{}{}
	applyInferaRoleFields(worker, common.DynamoRoleWorker, "nixl", false)
	assert.Equal(t, worker["componentType"], "worker")
	assert.Equal(t, worker["role"], "mixed")
}

// A serving worker must keep its readiness probe. Workers roll surge-first,
// so the probe is what holds the rollout back until the replacement has
// registered; without it every pod is Ready the moment it is Running and the
// rollout retires the pod that is still serving.
func TestInferaServingWorkersKeepTheirReadinessProbe(t *testing.T) {
	for _, role := range []string{
		common.DynamoRoleWorker, common.DynamoRolePrefill, common.DynamoRoleDecode,
	} {
		slot := map[string]interface{}{}
		applyInferaRoleFields(slot, role, "nixl", false)
		_, skipped := slot[inferaSkipReadinessField]
		assert.Equal(t, skipped, false,
			"role %s: without a probe the rollout retires the old pod early", role)
	}
}

// An idle worker is the one case that must skip it: its engine is launched
// out-of-band afterwards, so it never registers, never opens its readiness
// port, and would sit NotReady forever.
func TestInferaIdleWorkersSkipTheReadinessProbe(t *testing.T) {
	for _, role := range []string{
		common.DynamoRoleWorker, common.DynamoRolePrefill, common.DynamoRoleDecode,
	} {
		slot := map[string]interface{}{}
		applyInferaRoleFields(slot, role, "nixl", true)
		assert.Equal(t, slot[inferaSkipReadinessField], true, "role %s", role)
	}
}

// The annotation names roles, so it must reach exactly the roles it lists.
func TestNormalizeInferaIDEPAppliesIdlePerRole(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRolePrefill, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, nil, []int{1, 1, 1})
	v1.SetAnnotation(workload, v1.InferaIdleRolesAnnotation, common.DynamoRoleDecode)
	obj := inferaObject(nil, nil, nil)

	assert.NilError(t, normalizeInferaIDEP(obj, workload))

	services, found, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	assert.NilError(t, err)
	assert.Assert(t, found)
	prefill := services["role1"].(map[string]interface{})
	decode := services["role2"].(map[string]interface{})

	_, prefillSkipped := prefill[inferaSkipReadinessField]
	assert.Equal(t, prefillSkipped, false, "prefill serves, so it keeps the probe")
	assert.Equal(t, decode[inferaSkipReadinessField], true, "decode was listed as idle")
}

// slotEnv returns the main container's env of a rendered IDEP slot as a map.
func slotEnv(t *testing.T, obj *unstructured.Unstructured, slot string) map[string]string {
	t.Helper()
	containers, found, err := jobutils.NestedSlice(obj.Object,
		[]string{"spec", "services", slot, "extraPodSpec", "containers"})
	assert.NilError(t, err)
	assert.Assert(t, found)
	out := map[string]string{}
	for _, c := range containers {
		m := c.(map[string]interface{})
		if m["name"] != "main" {
			continue
		}
		env, _ := m["env"].([]interface{})
		for _, e := range env {
			kv := e.(map[string]interface{})
			out[kv["name"].(string)] = fmt.Sprint(kv["value"])
		}
	}
	return out
}

// Every worker slot gets its own readiness port, so prefill and decode pods
// sharing a hostNetwork node do not contend for one port. The operator probes
// whatever INFERA_READINESS_PORT the container carries.
func TestNormalizeInferaIDEPAssignsDistinctReadinessPorts(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRolePrefill,
		common.DynamoRoleDecode, common.DynamoRolePrefill, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, nil, []int{1, 1, 1, 1, 1})
	obj := inferaObject(nil, nil, nil, nil, nil)

	assert.NilError(t, normalizeInferaIDEP(obj, workload))

	_, frontendHasPort := slotEnv(t, obj, "role0")[common.InferaReadinessPortEnv]
	assert.Equal(t, frontendHasPort, false, "the frontend opens no readiness port")
	seen := map[int]bool{}
	for i := 1; i < len(roles); i++ {
		raw := slotEnv(t, obj, "role"+strconv.Itoa(i))[common.InferaReadinessPortEnv]
		port, err := strconv.Atoi(raw)
		assert.NilError(t, err, "role%d port %q", i, raw)
		assert.Assert(t, port >= inferaReadinessPortMin && port < inferaReadinessPortMax,
			"role%d port %d outside the range", i, port)
		assert.Assert(t, !seen[port], "role%d reuses port %d", i, port)
		seen[port] = true
	}
}

// A port the creator set through env applies to every container and is what
// sync keeps writing, so a random port must not replace it.
func TestNormalizeInferaIDEPKeepsACreatorReadinessPort(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRoleWorker}
	workload := newInferaWorkload(roles, nil, []int{1, 1})
	workload.Spec.Env = map[string]string{common.InferaReadinessPortEnv: "31000"}
	obj := inferaObject(nil, nil)

	assert.NilError(t, normalizeInferaIDEP(obj, workload))

	_, set := slotEnv(t, obj, "role1")[common.InferaReadinessPortEnv]
	assert.Equal(t, set, false, "normalize must leave the creator's env value in charge")
}

// A slot with no main container has nowhere to carry the port; it is left
// untouched instead of gaining a container or failing the render.
func TestSetInferaReadinessPortSkipsASlotWithoutAMainContainer(t *testing.T) {
	sidecar := map[string]interface{}{"name": "sidecar"}
	slot := map[string]interface{}{
		"extraPodSpec": map[string]interface{}{
			"containers": []interface{}{"not-a-container", sidecar},
		},
	}
	setInferaReadinessPort(slot, "role1", 12345)
	_, hasEnv := sidecar["env"]
	assert.Equal(t, hasEnv, false)

	bare := map[string]interface{}{}
	setInferaReadinessPort(bare, "role2", 12345)
	_, hasExtra := bare["extraPodSpec"]
	assert.Equal(t, hasExtra, false)
}

// SaFE's fixed host ports, such as the RayJob metrics port, are held by other
// hostNetwork workloads on the node, so the readiness ports start from them as
// used.
func TestInferaReadinessPortsStartWithSaFEFixedHostPorts(t *testing.T) {
	used := inferaReservedHostPorts()
	_, reserved := used[common.RayJobMetricsPort]
	assert.Assert(t, reserved, "the RayJob metrics port must be reserved")
}

// The chart's RayJob template exports Ray metrics on the port SaFE reserves: every group passes
// common.RayJobMetricsPort to Ray as metrics-export-port and declares it as the metrics container port, so the
// three cannot drift apart again.
func TestRayJobTemplateExportsMetricsOnTheReservedPort(t *testing.T) {
	data, err := os.ReadFile(primusSafeChart + "/templates/configmap/ray_job_template.yaml")
	assert.NilError(t, err)
	// The Helm expressions only fill in names, images and NCCL settings, so they are blanked out to parse it.
	// Lines holding only a control action, such as the per-cluster range, are dropped first.
	data = regexp.MustCompile(`(?m)^[ \t]*\{\{-[^}]*\}\}\n`).ReplaceAll(data, nil)
	data = regexp.MustCompile(`\{\{[^}]*\}\}`).ReplaceAll(data, []byte("x"))
	configmap := &corev1.ConfigMap{}
	assert.NilError(t, yamlutil.Unmarshal(data, configmap))
	rayJob := map[string]interface{}{}
	assert.NilError(t, yamlutil.Unmarshal([]byte(configmap.Data["template"]), &rayJob))

	head, found, err := unstructured.NestedMap(rayJob, "spec", "rayClusterSpec", "headGroupSpec")
	assert.Assert(t, err == nil && found, "the template has no head group")
	workers, found, err := unstructured.NestedSlice(rayJob, "spec", "rayClusterSpec", "workerGroupSpecs")
	assert.Assert(t, err == nil && found && len(workers) > 0, "the template has no worker group")
	groups := map[string]map[string]interface{}{"head": head}
	for i, w := range workers {
		groups[fmt.Sprintf("worker group %d", i)] = w.(map[string]interface{})
	}
	want := strconv.Itoa(common.RayJobMetricsPort)
	for name, group := range groups {
		port, _, _ := unstructured.NestedString(group, "rayStartParams", "metrics-export-port")
		assert.Equal(t, port, want, "%s: metrics-export-port", name)
		containers, _, _ := unstructured.NestedSlice(group, "template", "spec", "containers")
		assert.Assert(t, len(containers) > 0, "%s has no container", name)
		declared := ""
		ports, _, _ := unstructured.NestedSlice(containers[0].(map[string]interface{}), "ports")
		for _, p := range ports {
			if p := p.(map[string]interface{}); p["name"] == "metrics" {
				declared = fmt.Sprint(p["containerPort"])
			}
		}
		assert.Equal(t, declared, want, "%s: metrics container port", name)
	}
}

// A range with no free port is an error, not an endless loop in reconcile.
func TestRandomInferaReadinessPortFailsWhenTheRangeIsFull(t *testing.T) {
	used := map[int]struct{}{}
	for p := inferaReadinessPortMin; p < inferaReadinessPortMax; p++ {
		used[p] = struct{}{}
	}
	_, err := randomInferaReadinessPort(used)
	assert.Assert(t, err != nil)

	delete(used, inferaReadinessPortMin)
	port, err := randomInferaReadinessPort(used)
	if err == nil {
		assert.Equal(t, port, inferaReadinessPortMin, "only one port was free")
	}
}

func TestBuildRequiredMatchExpression(t *testing.T) {
	// Non-default workspace contributes a workspace match expression.
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Workspace = "ws-1"
	exprs := buildRequiredMatchExpression(w)
	assert.Assert(t, len(exprs) >= 1)

	// Default-namespace workspace with no customer labels -> no expressions.
	w2 := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w2"}}
	w2.Spec.Workspace = corev1.NamespaceDefault
	exprs2 := buildRequiredMatchExpression(w2)
	assert.Equal(t, len(exprs2), 0)
}

func TestModifyInitContainerVolumeMounts(t *testing.T) {
	path := []string{"spec", "spec", "initContainers"}
	existingMount := map[string]interface{}{"mountPath": "/pre-existing", "name": "pre-existing"}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"spec": map[string]interface{}{
				"initContainers": []interface{}{
					map[string]interface{}{
						"name":         "an-init-container",
						"volumeMounts": []interface{}{existingMount},
					},
				},
			},
		},
	}}
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "runner"}}
	// Two arbitrary persistent host paths; the test does not assume any
	// particular volume name or mount path, only that whatever
	// buildPersistentVolumeMounts produces is appended to the init container.
	w.Spec.Hostpath = []string{"/data-a", "/data-b"}

	err := modifyInitContainerVolumeMounts(obj, w, nil, path)
	assert.NilError(t, err)

	// The init container's mounts must be its original mounts followed by
	// exactly the workload's persistent mounts (nothing dropped, nothing extra).
	expected := append([]interface{}{existingMount}, buildPersistentVolumeMounts(w, nil)...)
	initContainers, _, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	got := initContainers[0].(map[string]interface{})["volumeMounts"].([]interface{})
	assert.DeepEqual(t, got, expected)
}

func TestBuildPersistentVolumeMountsOrdersAncestorsFirst(t *testing.T) {
	// The sandbox layout: a workspace volume with EnableUserDir nests a
	// read-write /shared_nfs/users/{user_id} inside the read-only /shared_nfs
	// that comes from Spec.Hostpath. buildPersistentVolumeMounts builds the
	// workspace volumes first, so without ordering the nested mount would be
	// emitted before the ancestor it lives in. The kubelet mounts in list
	// order, so that would set up the writable window and then mount the
	// read-only ancestor over it, and writes into the user directory would
	// fail with EROFS despite readOnly: false.
	const userId = "7fda556669b09dcec5d779438e7432c5"
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:        "sandbox",
		Labels:      map[string]string{v1.UserIdLabel: userId},
		Annotations: map[string]string{v1.UseWorkspaceStorageAnnotation: v1.TrueStr},
	}}
	w.Spec.GroupVersionKind.Kind = common.SandboxKind
	w.Spec.Hostpath = []string{"/shared_nfs"}
	ws := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Id: 1, MountPath: "/shared_nfs", EnableUserDir: true},
	}}}

	mounts := buildPersistentVolumeMounts(w, ws)
	assert.Equal(t, len(mounts), 2)

	// The read-only ancestor first, then the read-write window inside it.
	ancestor := mounts[0].(map[string]interface{})
	assert.Equal(t, ancestor["mountPath"], "/shared_nfs")
	assert.Equal(t, ancestor["readOnly"], true)

	nested := mounts[1].(map[string]interface{})
	assert.Equal(t, nested["mountPath"], "/shared_nfs/users/"+userId)
	assert.Equal(t, nested["subPath"], "users/"+userId)
	assert.Equal(t, nested["readOnly"], false)
}

func TestGithubRunnerWritableMountPath(t *testing.T) {
	const userId = "user-1"
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   "runner-wl",
		Labels: map[string]string{v1.UserIdLabel: userId},
		Annotations: map[string]string{
			v1.UseWorkspaceStorageAnnotation: v1.TrueStr,
		},
	}}

	plain := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/ceph"},
	}}}
	path, err := githubRunnerWritableMountPath(workload, plain)
	assert.NilError(t, err)
	assert.Equal(t, path, "/ceph")
	root, err := githubRunnerStateRoot(workload, plain)
	assert.NilError(t, err)
	assert.Equal(t, root, "/ceph/github-runners/runner-wl")

	userDir := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/shared_nfs", EnableUserDir: true},
	}}}
	path, err = githubRunnerWritableMountPath(workload, userDir)
	assert.NilError(t, err)
	assert.Equal(t, path, "/shared_nfs/users/"+userId)

	readonly := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/ceph", AccessMode: corev1.ReadOnlyMany},
	}}}
	_, err = githubRunnerWritableMountPath(workload, readonly)
	assert.ErrorContains(t, err, "writable workspace volume")

	withEmptyPath := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS},
		{Type: v1.PFS, MountPath: "/valid"},
	}}}
	path, err = githubRunnerWritableMountPath(workload, withEmptyPath)
	assert.NilError(t, err)
	assert.Equal(t, path, "/valid")

	dualPFS := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.PFS, MountPath: "/wekafs"},
		{Type: v1.PFS, MountPath: "/wekafs", EnableUserDir: true},
	}}}
	path, err = githubRunnerWritableMountPath(workload, dualPFS)
	assert.NilError(t, err)
	assert.Equal(t, path, "/wekafs")
	root, err = githubRunnerStateRoot(workload, dualPFS)
	assert.NilError(t, err)
	assert.Equal(t, root, "/wekafs/github-runners/runner-wl")
}

func TestApplyGithubRunnerPodSecurityContextUsesPFSGroupWithoutChown(t *testing.T) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{v1.UseWorkspaceStorageAnnotation: v1.TrueStr},
	}}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
			"securityContext": map[string]interface{}{
				"fsGroup":             int64(1000),
				"fsGroupChangePolicy": "OnRootMismatch",
			},
		}}},
	}}
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	spec := v1.ResourceSpec{PrePaths: []string{"spec"}, PodSpecPaths: []string{"template", "spec"}}
	assert.NilError(t, applyGithubRunnerPodSecurityContext(obj, workload, workspace, spec))
	_, found, err := unstructured.NestedInt64(
		obj.Object, "spec", "template", "spec", "securityContext", "fsGroup")
	assert.NilError(t, err)
	assert.Assert(t, !found)
	_, found, err = unstructured.NestedString(
		obj.Object, "spec", "template", "spec", "securityContext", "fsGroupChangePolicy")
	assert.NilError(t, err)
	assert.Assert(t, !found)
	groups, found, err := unstructured.NestedSlice(
		obj.Object, "spec", "template", "spec", "securityContext", "supplementalGroups")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.DeepEqual(t, groups, []interface{}{githubRunnerPFSSupplementalGroup})
}

func TestApplyGithubRunnerPodSecurityContextKeepsJSONGroupIDs(t *testing.T) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{v1.UseWorkspaceStorageAnnotation: v1.TrueStr},
	}}
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	spec := v1.ResourceSpec{PrePaths: []string{"spec"}, PodSpecPaths: []string{"template", "spec"}}

	for _, existing := range []interface{}{
		float64(githubRunnerPFSSupplementalGroup),
		json.Number("1000"),
		int64(githubRunnerPFSSupplementalGroup),
	} {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
				"securityContext": map[string]interface{}{
					"supplementalGroups": []interface{}{existing},
				},
			}}},
		}}
		assert.NilError(t, applyGithubRunnerPodSecurityContext(obj, workload, workspace, spec))
		assert.NilError(t, applyGithubRunnerPodSecurityContext(obj, workload, workspace, spec))
		groups, found, err := unstructured.NestedSlice(
			obj.Object, "spec", "template", "spec", "securityContext", "supplementalGroups")
		assert.NilError(t, err)
		assert.Assert(t, found)
		assert.Equal(t, len(groups), 1)
	}

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "StatefulSet",
		"spec":       map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{}}},
	}}
	assert.NilError(t, applyGithubRunnerPodSecurityContext(obj, workload, workspace, spec))
	raw, err := obj.MarshalJSON()
	assert.NilError(t, err)
	roundTripped := &unstructured.Unstructured{}
	assert.NilError(t, roundTripped.UnmarshalJSON(raw))
	assert.NilError(t, applyGithubRunnerPodSecurityContext(roundTripped, workload, workspace, spec))
	groups, found, err := unstructured.NestedSlice(
		roundTripped.Object, "spec", "template", "spec", "securityContext", "supplementalGroups")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.Equal(t, len(groups), 1)
}

func TestApplyGithubRunnerPodSecurityContextSkipsNonPFSWorkspace(t *testing.T) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{v1.UseWorkspaceStorageAnnotation: v1.TrueStr},
	}}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{}}},
	}}
	workspace := &v1.Workspace{Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
		{Type: v1.HOSTPATH, MountPath: "/data", HostPath: "/apps"},
	}}}
	spec := v1.ResourceSpec{PrePaths: []string{"spec"}, PodSpecPaths: []string{"template", "spec"}}
	assert.NilError(t, applyGithubRunnerPodSecurityContext(obj, workload, workspace, spec))
	_, found, err := unstructured.NestedInt64(obj.Object, "spec", "template", "spec", "securityContext", "fsGroup")
	assert.NilError(t, err)
	assert.Assert(t, !found)
}

func TestExternalMatchExpressionDropsUserNodeConstraints(t *testing.T) {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w"},
		Status: v1.WorkloadStatus{
			ExternalExecution: &v1.WorkloadExternalExecution{
				ClaimId: "claim-1",
				Placements: []v1.WorkloadExternalPlacement{{
					NodeName: "vk-approved",
				}},
			},
		},
	}
	w.Spec.Workspace = "ws-1"
	w.Spec.CustomerLabels = map[string]string{
		common.SpecifiedNodes: "node-a node-b",
		common.ExcludedNodes:  "node-c",
		"team":                "ml",
	}
	exprs := buildRequiredMatchExpression(w)
	hostnameIn := 0
	sawTeam := false
	for _, raw := range exprs {
		m := raw.(map[string]interface{})
		switch m["key"] {
		case v1.K8sHostName:
			hostnameIn++
			assert.Equal(t, m["operator"], "In")
			assert.DeepEqual(t, m["values"], []interface{}{"vk-approved"})
		case "team":
			sawTeam = true
		}
	}
	assert.Equal(t, hostnameIn, 1)
	assert.Assert(t, sawTeam)
}

// Virtual nodes carry no SaFE workspace label, so external pods are confined by the
// approved hostnames alone; native pods keep the workspace label.
func TestExternalMatchExpressionOmitsWorkspaceLabel(t *testing.T) {
	hasWorkspaceKey := func(exprs []interface{}) bool {
		for _, raw := range exprs {
			if raw.(map[string]interface{})["key"] == v1.WorkspaceIdLabel {
				return true
			}
		}
		return false
	}
	external := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"},
		Status: v1.WorkloadStatus{ExternalExecution: &v1.WorkloadExternalExecution{
			ClaimId:    "claim-1",
			Placements: []v1.WorkloadExternalPlacement{{NodeName: "vk-approved"}},
		}}}
	external.Spec.Workspace = "ws-1"
	assert.Assert(t, !hasWorkspaceKey(buildRequiredMatchExpression(external)))

	native := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "n"}}
	native.Spec.Workspace = "ws-1"
	assert.Assert(t, hasWorkspaceKey(buildRequiredMatchExpression(native)))
}

func TestBuildRequiredMatchExpressionExcludedNodes(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	w.Spec.Workspace = corev1.NamespaceDefault
	w.Spec.CustomerLabels = map[string]string{common.ExcludedNodes: "node-a node-b"}
	exprs := buildRequiredMatchExpression(w)
	// Excluded nodes produce a NotIn host-name expression.
	assert.Assert(t, len(exprs) >= 1)
	m := exprs[0].(map[string]interface{})
	assert.Equal(t, m["operator"], "NotIn")
}

// newInferaWorkload builds an InferaDeployment workload with the given roles,
// the subset of them that run multi-node, and one resource per role.
func newInferaWorkload(roles, multinodeRoles []string, replicas []int) *v1.Workload {
	resources := make([]v1.WorkloadResource, len(replicas))
	for i, r := range replicas {
		resources[i] = v1.WorkloadResource{Replica: r, CPU: "1", Memory: "1Gi"}
	}
	return &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-idep",
			Annotations: map[string]string{
				v1.MainContainerAnnotation:        "main",
				v1.InferaServiceRolesAnnotation:   strings.Join(roles, ","),
				v1.InferaMultinodeRolesAnnotation: strings.Join(multinodeRoles, ","),
			},
		},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{
				Kind:    common.InferaDeploymentKind,
				Version: common.DefaultVersion,
			},
			Resources: resources,
		},
	}
}

// TestExpectedReplica pins the one place the drift check and the write agree on
// what "replicas" should be. A multi-node Infera role keeps replicas=1 because
// its node count lives in numberOfNodes (normalizeInferaIDEP); every other role
// scales normally.
func TestExpectedReplica(t *testing.T) {
	roles := []string{"frontend", "prefill", "decode"}

	cases := []struct {
		name     string
		workload *v1.Workload
		id       int
		want     int64
	}{
		{
			name: "non-infera scales normally",
			workload: &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{Name: "pyt"},
				Spec: v1.WorkloadSpec{
					GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: common.DefaultVersion},
					Resources:        []v1.WorkloadResource{{Replica: 4}},
				},
			},
			id:   0,
			want: 4,
		},
		{
			name:     "infera single-node role scales normally",
			workload: newInferaWorkload(roles, []string{"decode"}, []int{4, 2, 8}),
			id:       0,
			want:     4,
		},
		{
			name:     "infera multi-node role pins to one group",
			workload: newInferaWorkload(roles, []string{"decode"}, []int{4, 2, 8}),
			id:       2,
			want:     1,
		},
		{
			name:     "infera multi-node role with a single node is unaffected",
			workload: newInferaWorkload(roles, []string{"decode"}, []int{4, 2, 1}),
			id:       2,
			want:     1,
		},
		{
			name:     "id past the resource list",
			workload: newInferaWorkload(roles, nil, []int{4}),
			id:       3,
			want:     0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, expectedReplica(tc.workload, tc.id), tc.want)
		})
	}
}

// TestInferaLauncherFlags pins which roles the create path actually injects
// flags for. Only these roles may be excused from a plain entrypoint
// comparison; a frontend or single-node worker carries exactly what
// buildCommands produced, so an edit to it must reach the object.
func TestInferaLauncherFlags(t *testing.T) {
	disagg := func(mode string) string {
		return fmt.Sprintf(
			"--disaggregation-mode %s --disaggregation-transfer-backend %s --disaggregation-bootstrap-port %d",
			mode, common.InferaDefaultKVBackend, common.DynamoBootstrapPort)
	}
	multinode := func(n int) string {
		return fmt.Sprintf("--nnodes %d --node-rank $LWS_WORKER_INDEX --dist-init-addr $LWS_LEADER_ADDRESS:%d",
			n, common.DynamoMultinodeDistInitPort)
	}
	pd := []string{common.DynamoRoleFrontend, common.DynamoRolePrefill, common.DynamoRoleDecode}

	cases := []struct {
		name     string
		workload *v1.Workload
		id       int
		want     string
	}{
		{
			name: "non-infera",
			workload: &v1.Workload{
				Spec: v1.WorkloadSpec{
					GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: common.DefaultVersion},
					Resources:        []v1.WorkloadResource{{Replica: 4}},
				},
			},
			id:   0,
			want: "",
		},
		{
			name:     "frontend gets nothing",
			workload: newInferaWorkload(pd, nil, []int{1, 1, 1}),
			id:       0,
			want:     "",
		},
		{
			name:     "default two-role worker gets nothing",
			workload: newInferaWorkload(nil, nil, []int{1, 1}),
			id:       1,
			want:     "",
		},
		{
			name:     "prefill gets the disaggregation flags",
			workload: newInferaWorkload(pd, nil, []int{1, 1, 1}),
			id:       1,
			want:     disagg("prefill"),
		},
		{
			name:     "decode gets the disaggregation flags",
			workload: newInferaWorkload(pd, nil, []int{1, 1, 1}),
			id:       2,
			want:     disagg("decode"),
		},
		{
			name:     "multi-node decode gets both sets, disaggregation first",
			workload: newInferaWorkload(pd, []string{common.DynamoRoleDecode}, []int{1, 1, 4}),
			id:       2,
			want:     disagg("decode") + " " + multinode(4),
		},
		{
			name:     "multi-node worker gets only the multi-node flags",
			workload: newInferaWorkload(nil, []string{common.DynamoRoleWorker}, []int{1, 2}),
			id:       1,
			want:     multinode(2),
		},
		{
			name:     "a multi-node role with one node is a single node",
			workload: newInferaWorkload(nil, []string{common.DynamoRoleWorker}, []int{1, 1}),
			id:       1,
			want:     "",
		},
		{
			name:     "id past the resource list",
			workload: newInferaWorkload(pd, nil, []int{1}),
			id:       2,
			want:     "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, inferaLauncherFlags(tc.workload, tc.id), tc.want)
		})
	}
}

// inferaObject renders a minimal IDEP holding one services.role<i> slot per
// command, each with a "main" container. A nil command leaves that container
// without one, which is the shape the create path sees.
func inferaObject(commands ...[]interface{}) *unstructured.Unstructured {
	services := map[string]interface{}{}
	for i, cmd := range commands {
		main := map[string]interface{}{"name": "main", "image": "infera:old"}
		if cmd != nil {
			main["command"] = cmd
		}
		services["role"+strconv.Itoa(i)] = map[string]interface{}{
			"replicas": int64(1),
			"extraPodSpec": map[string]interface{}{
				"containers": []interface{}{main},
			},
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "infera.amd.com/v1alpha1",
		"kind":       common.InferaDeploymentKind,
		"metadata": map[string]interface{}{
			"name":        "test-idep",
			"annotations": map[string]interface{}{v1.MainContainerAnnotation: "main"},
		},
		"spec": map[string]interface{}{"services": services},
	}}
}

// inferaResourceSpec is the rendered chart's IDEP slot spec: the slot's
// extraPodSpec is a bare core/v1 PodSpec, so it is both the template path and
// the pod spec path.
func inferaResourceSpec(id int) v1.ResourceSpec {
	return v1.ResourceSpec{
		PrePaths:      []string{"spec", "services", "role" + strconv.Itoa(id)},
		TemplatePaths: []string{"extraPodSpec"},
		PodSpecPaths:  []string{"extraPodSpec"},
		ReplicasPaths: []string{"replicas"},
	}
}

func inferaResourceTemplate(slots int) *v1.ResourceTemplate {
	specs := make([]v1.ResourceSpec, slots)
	for i := range specs {
		specs[i] = inferaResourceSpec(i)
	}
	return &v1.ResourceTemplate{Spec: v1.ResourceTemplateSpec{
		GroupVersionKind: v1.GroupVersionKind{Kind: common.InferaDeploymentKind},
		ResourceSpecs:    specs,
	}}
}

// inferaMainContainer returns the rendered main container of slot id.
func inferaMainContainer(t *testing.T, obj *unstructured.Unstructured, id int) map[string]interface{} {
	t.Helper()
	containers, found, err := jobutils.NestedSlice(obj.Object,
		[]string{"spec", "services", "role" + strconv.Itoa(id), "extraPodSpec", "containers"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	for _, c := range containers {
		m := c.(map[string]interface{})
		if m["name"] == "main" {
			return m
		}
	}
	t.Fatalf("no main container in slot role%d", id)
	return nil
}

// decodedPayload returns the launcher payload of a rendered command, decoded.
func decodedPayload(t *testing.T, cmd interface{}) string {
	t.Helper()
	slice, ok := cmd.([]interface{})
	assert.Assert(t, ok)
	assert.Assert(t, len(slice) == 3)
	payload, ok := launcherEntryPayload(slice[2].(string))
	assert.Assert(t, ok)
	return stringutil.Base64Decode(payload)
}

// TestUpdateContainersSyncsInferaEntrypoint is the regression that a
// kind-wide entrypoint exemption introduced: the default two-role IDEP
// (frontend + worker, the shape GetInferaServiceRoles falls back to) has no
// injected flags at all, so skipping the rebuild left the old engine arguments
// running under a freshly synced image, with no error and no event.
func TestUpdateContainersSyncsInferaEntrypoint(t *testing.T) {
	workload := newInferaWorkload(nil, nil, []int{1, 1})
	workload.Spec.EntryPoints = []string{
		stringutil.Base64Encode("serve --model /models/new"),
		stringutil.Base64Encode("worker --model /models/new"),
	}
	workload.Spec.Images = []string{"infera:new", "infera:new"}

	stale := []interface{}{"/bin/sh", "-c", "exec " + Launcher + " " + stringutil.Base64Encode("serve --model /models/old")}
	obj := inferaObject(stale, nil)

	// Control: the object is stale in a way the rebuild has to correct, and
	// this role really does get no injected flags to preserve.
	assert.Equal(t, inferaLauncherFlags(workload, 0), "")
	assert.Assert(t, len(buildCommands(workload, 0)) > 0)
	assert.Assert(t, decodedPayload(t, stale) != "serve --model /models/new")

	assert.NilError(t, updateContainers(workload, obj, inferaResourceSpec(0), 0))

	main := inferaMainContainer(t, obj, 0)
	assert.Equal(t, decodedPayload(t, main["command"]), "serve --model /models/new")
	assert.Equal(t, main["image"], "infera:new")
	assert.Assert(t, main["resources"] != nil)
}

// TestUpdateContainersRegraftsInferaFlags is the other half: a role that does
// carry injected flags must keep them across the rebuild, or the sync degrades
// a PD deployment to aggregated and drops the multi-node wiring.
func TestUpdateContainersRegraftsInferaFlags(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRolePrefill, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{1, 1, 2})
	workload.Spec.EntryPoints = []string{"", "", stringutil.Base64Encode("serve --model /models/new")}

	stale := []interface{}{"/bin/sh", "-c", "exec " + Launcher + " " +
		stringutil.Base64Encode("serve --model /models/old --disaggregation-mode decode")}
	obj := inferaObject(nil, nil, stale)

	assert.NilError(t, updateContainers(workload, obj, inferaResourceSpec(2), 2))

	main := inferaMainContainer(t, obj, 2)
	assert.Equal(t, decodedPayload(t, main["command"]),
		"serve --model /models/new"+
			" --disaggregation-mode decode"+
			" --disaggregation-transfer-backend "+common.InferaDefaultKVBackend+
			fmt.Sprintf(" --disaggregation-bootstrap-port %d", common.DynamoBootstrapPort)+
			" --nnodes 2 --node-rank $LWS_WORKER_INDEX"+
			fmt.Sprintf(" --dist-init-addr $LWS_LEADER_ADDRESS:%d", common.DynamoMultinodeDistInitPort))
}

// TestUpdateContainersBuildsInferaCommandOnCreate covers the create path:
// generateK8sObject runs applyWorkloadSpecToObject before normalizeInferaIDEP,
// and the shipped IDEP template declares no command on containers[main], so
// updateContainers is the only writer of one.
func TestUpdateContainersBuildsInferaCommandOnCreate(t *testing.T) {
	workload := newInferaWorkload([]string{common.DynamoRoleFrontend}, nil, []int{1})
	// EntryPoints carries the base64 payload launcher.sh decodes, which is the
	// form appendLauncherArgs rewrites.
	workload.Spec.EntryPoints = []string{stringutil.Base64Encode("serve --model /models/m")}

	obj := inferaObject(nil)
	assert.NilError(t, updateContainers(workload, obj, inferaResourceSpec(0), 0))

	main := inferaMainContainer(t, obj, 0)
	assert.DeepEqual(t, main["command"], buildCommands(workload, 0))

	// appendLauncherArgs needs the three-element launcher form to graft the
	// disaggregation and multi-node flags onto; a container left without a
	// command would silently keep none.
	_, ok := appendLauncherArgs(main["command"].([]interface{}), "--nnodes 2")
	assert.Assert(t, ok)
}

// TestInferaCreatePathIsIdempotent runs the create order for a PD deployment -
// updateContainers, then normalizeInferaIDEP - and checks the flags
// updateContainers now grafts are not appended a second time. Per-flag dedup in
// stripUserDeclaredFlags is what makes the second pass a no-op; a duplicate
// would crash the worker, because dynamo.sglang's argparse rejects one.
func TestInferaCreatePathIsIdempotent(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRolePrefill, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{1, 1, 2})
	for range roles {
		workload.Spec.EntryPoints = append(workload.Spec.EntryPoints,
			stringutil.Base64Encode("serve --model /models/m"))
	}

	obj := inferaObject(nil, nil, nil)
	for i := range roles {
		assert.NilError(t, updateContainers(workload, obj, inferaResourceSpec(i), i))
	}
	afterWrite := decodedPayload(t, inferaMainContainer(t, obj, 2)["command"])

	assert.NilError(t, normalizeInferaIDEP(obj, workload))

	main := inferaMainContainer(t, obj, 2)
	assert.Equal(t, decodedPayload(t, main["command"]), afterWrite)
	assert.Equal(t, strings.Count(afterWrite, "--disaggregation-mode "), 1)
	assert.Equal(t, strings.Count(afterWrite, "--nnodes "), 1)

	// And the object the second pass produces is what the drift check expects
	// to find, so a steady-state IDEP does not resync on every reconcile.
	assert.DeepEqual(t, main["command"], expectedCommands(workload, 2))
}

// TestIsEntrypointChangedInfera is the read side. It has to distinguish a role
// whose rendered command is exactly buildCommands' output - where a plain
// comparison is correct - from one carrying injected flags, where comparing
// against the bare entrypoint would report drift forever.
func TestIsEntrypointChangedInfera(t *testing.T) {
	entry := stringutil.Base64Encode("serve --model /models/new")
	staleEntry := stringutil.Base64Encode("serve --model /models/old")

	frontend := newInferaWorkload([]string{common.DynamoRoleFrontend}, nil, []int{1})
	frontend.Spec.EntryPoints = []string{entry}

	decode := newInferaWorkload([]string{common.DynamoRoleDecode}, []string{common.DynamoRoleDecode}, []int{2})
	decode.Spec.EntryPoints = []string{entry}

	staleDecode := newInferaWorkload([]string{common.DynamoRoleDecode}, []string{common.DynamoRoleDecode}, []int{2})
	staleDecode.Spec.EntryPoints = []string{staleEntry}

	cases := []struct {
		name     string
		workload *v1.Workload
		rendered []interface{}
		want     bool
	}{
		{
			name:     "flagless role in step",
			workload: frontend,
			rendered: expectedCommands(frontend, 0),
			want:     false,
		},
		{
			name:     "flagless role with an edited entrypoint",
			workload: frontend,
			rendered: []interface{}{"/bin/sh", "-c", "exec " + Launcher + " " + staleEntry},
			want:     true,
		},
		{
			name:     "injected role in step",
			workload: decode,
			rendered: expectedCommands(decode, 0),
			want:     false,
		},
		{
			name:     "injected role with an edited entrypoint",
			workload: decode,
			rendered: expectedCommands(staleDecode, 0),
			want:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := inferaObject(tc.rendered)
			rt := inferaResourceTemplate(1)

			// Control: the object really is readable, so a false below means
			// the comparison matched, not that the read missed the container.
			commands, err := jobutils.GetCommands(obj, rt, len(tc.workload.Spec.Resources))
			assert.NilError(t, err)
			assert.Equal(t, len(commands), 1)

			assert.Equal(t, isEntrypointChanged(tc.workload, obj, rt), tc.want)
		})
	}
}

// setInferaResources writes onto slot id the container limits updateContainers
// would produce for Resources[id], so a drift test can vary replicas alone.
func setInferaResources(t *testing.T, obj *unstructured.Unstructured, workload *v1.Workload, id int) {
	t.Helper()
	rl, err := commonworkload.GetPodResourceList(&workload.Spec.Resources[id])
	assert.NilError(t, err)
	limits := map[string]interface{}{}
	for k, v := range rl {
		limits[string(k)] = v.String()
	}
	path := []string{"spec", "services", "role" + strconv.Itoa(id), "extraPodSpec", "containers"}
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	for _, c := range containers {
		if m := c.(map[string]interface{}); m["name"] == "main" {
			m["resources"] = map[string]interface{}{"limits": limits}
		}
	}
	assert.NilError(t, jobutils.SetNestedField(obj.Object, containers, path))
}

// TestIsResourceChangedInferaMultinode pins the drift check to expectedReplica.
// A multi-node role's object carries replicas=1 with the node count in
// numberOfNodes, so comparing against Resources[i].Replica would report drift
// on every reconcile - and each resync also rewrites replicas to n while
// numberOfNodes stays n, which is n groups of n nodes.
func TestIsResourceChangedInferaMultinode(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{2, 4})

	obj := inferaObject(nil, nil)
	rt := inferaResourceTemplate(2)
	for i := range roles {
		setInferaResources(t, obj, workload, i)
	}
	replicasPath := func(id int) []string {
		return []string{"spec", "services", "role" + strconv.Itoa(id), "replicas"}
	}
	assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(2), replicasPath(0)))
	assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(1), replicasPath(1)))

	// Control: both slots are readable and their resources already agree, so
	// the verdict below is the replica comparison and nothing else.
	replicaList, resourceList, err := jobutils.GetResources(obj, rt, "", len(workload.Spec.Resources))
	assert.NilError(t, err)
	assert.Equal(t, len(replicaList), 2)
	assert.Equal(t, len(resourceList), 2)

	assert.Equal(t, isResourceChanged(workload, obj, rt), false)

	// The count normalizeInferaIDEP does not write is drift.
	assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(4), replicasPath(1)))
	assert.Equal(t, isResourceChanged(workload, obj, rt), true)
}

// TestUpdateReplicaInfera is the write half of the same agreement: the value
// updateReplica puts in the object has to be the one the drift check expects.
func TestUpdateReplicaInfera(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{2, 4})
	obj := inferaObject(nil, nil)

	for i := range roles {
		assert.NilError(t, updateReplica(workload, obj, inferaResourceSpec(i), i))
	}

	frontend, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "services", "role0", "replicas"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, frontend, int64(2))

	decode, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "services", "role1", "replicas"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, decode, int64(1))
}

// TestUpdateInferaNodeCount pins the field that has to move with --nnodes.
// A multi-node role's node count reaches the object twice - as numberOfNodes
// and inside the launcher flag - and the two disagreeing is silent: replicas
// stays 1, so no drift check fires, and the LeaderWorkerSet group never
// finishes its rendezvous.
func TestUpdateInferaNodeCount(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRoleDecode}
	nodesPath := []string{"spec", "services", "role1", "numberOfNodes"}

	t.Run("scale up rewrites numberOfNodes and --nnodes together", func(t *testing.T) {
		// The object as create left it: a two-node decode group.
		workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{1, 2})
		workload.Spec.EntryPoints = []string{"", stringutil.Base64Encode("serve --model /models/m")}
		obj := inferaObject(nil, expectedCommands(workload, 1))
		assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(2), nodesPath))

		// The user scales the decode role to four nodes.
		workload.Spec.Resources[1].Replica = 4
		assert.NilError(t, updateReplica(workload, obj, inferaResourceSpec(1), 1))
		assert.NilError(t, updateContainers(workload, obj, inferaResourceSpec(1), 1))

		nodes, found, err := jobutils.NestedInt64(obj.Object, nodesPath)
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, nodes, int64(4))

		payload := decodedPayload(t, inferaMainContainer(t, obj, 1)["command"])
		assert.Assert(t, strings.Contains(payload, "--nnodes 4"),
			"launcher flag must agree with numberOfNodes, got %q", payload)
		assert.Equal(t, strings.Count(payload, "--nnodes "), 1)

		// replicas stays pinned at one group, which is why nothing else would
		// have caught the mismatch.
		replicas, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "services", "role1", "replicas"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, replicas, int64(1))
	})

	t.Run("scale down to one node removes numberOfNodes", func(t *testing.T) {
		workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{1, 1})
		obj := inferaObject(nil, nil)
		assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(4), nodesPath))

		assert.NilError(t, updateReplica(workload, obj, inferaResourceSpec(1), 1))

		_, found, err := jobutils.NestedInt64(obj.Object, nodesPath)
		assert.NilError(t, err)
		assert.Equal(t, found, false,
			"a single-node role must not keep a stale numberOfNodes")

		// This is the shape normalizeInferaIDEP produces for one node: the
		// field absent and replicas carrying the count.
		replicas, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "services", "role1", "replicas"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, replicas, int64(1))
	})

	t.Run("role dropped from multinode-roles removes numberOfNodes", func(t *testing.T) {
		workload := newInferaWorkload(roles, nil, []int{1, 4})
		obj := inferaObject(nil, nil)
		assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(4), nodesPath))

		assert.NilError(t, updateReplica(workload, obj, inferaResourceSpec(1), 1))

		_, found, err := jobutils.NestedInt64(obj.Object, nodesPath)
		assert.NilError(t, err)
		assert.Equal(t, found, false)

		// No longer multi-node, so the role scales as replicas again.
		replicas, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "services", "role1", "replicas"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, replicas, int64(4))
	})

	t.Run("non-infera object is untouched", func(t *testing.T) {
		pytorch := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: "pyt"},
			Spec: v1.WorkloadSpec{
				GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: common.DefaultVersion},
				Resources:        []v1.WorkloadResource{{Replica: 2}},
			},
		}
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"numberOfNodes": int64(7)},
		}}
		spec := v1.ResourceSpec{PrePaths: []string{"spec"}, ReplicasPaths: []string{"replicas"}}
		assert.NilError(t, updateReplica(pytorch, obj, spec, 0))

		nodes, found, err := jobutils.NestedInt64(obj.Object, []string{"spec", "numberOfNodes"})
		assert.NilError(t, err)
		assert.Equal(t, found, true)
		assert.Equal(t, nodes, int64(7))
	})
}

// TestInferaNodeCountMatchesCreatePath ties the sync write to the create write:
// normalizeInferaIDEP and updateInferaNodeCount must land on the same field at
// the same path, or the sync silently writes a sibling nobody reads.
func TestInferaNodeCountMatchesCreatePath(t *testing.T) {
	roles := []string{common.DynamoRoleFrontend, common.DynamoRoleDecode}
	workload := newInferaWorkload(roles, []string{common.DynamoRoleDecode}, []int{1, 3})
	workload.Spec.EntryPoints = []string{"", stringutil.Base64Encode("serve --model /models/m")}

	created := inferaObject(nil, nil)
	for i := range roles {
		assert.NilError(t, updateContainers(workload, created, inferaResourceSpec(i), i))
		assert.NilError(t, updateReplica(workload, created, inferaResourceSpec(i), i))
	}
	assert.NilError(t, normalizeInferaIDEP(created, workload))

	synced := inferaObject(nil, nil)
	for i := range roles {
		assert.NilError(t, updateContainers(workload, synced, inferaResourceSpec(i), i))
		assert.NilError(t, updateReplica(workload, synced, inferaResourceSpec(i), i))
	}

	path := []string{"spec", "services", "role1", "numberOfNodes"}
	fromCreate, found, err := jobutils.NestedInt64(created.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	fromSync, found, err := jobutils.NestedInt64(synced.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, found, true)
	assert.Equal(t, fromSync, fromCreate)
	assert.Equal(t, fromSync, int64(3))
}

// TestAppendLauncherFlagsKeepsQuoting pins the splice: launcherEntryPayload
// strips the quotes off a quoted payload, so rebuilding the entry from the
// prefix alone would drop the closing quote and hand the shell an unterminated
// string.
func TestAppendLauncherFlagsKeepsQuoting(t *testing.T) {
	encoded := stringutil.Base64Encode("python -m sglang.launch_server")

	cases := []struct {
		name string
		full string
	}{
		{name: "bare payload", full: "exec " + Launcher + " " + encoded},
		{name: "single quoted", full: "exec " + Launcher + " '" + encoded + "'"},
		{name: "double quoted", full: "exec " + Launcher + " \"" + encoded + "\""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, ok := appendLauncherFlags(c.full, "--nnodes 2")
			assert.Assert(t, ok)

			// The launcher prefix and whatever wrapped the payload survive:
			// only the base64 run between them is replaced.
			head := c.full[:strings.Index(c.full, encoded)]
			tail := c.full[strings.Index(c.full, encoded)+len(encoded):]
			assert.Assert(t, strings.HasPrefix(out, head), "lost the prefix: %q", out)
			assert.Assert(t, strings.HasSuffix(out, tail), "lost the trailing quote: %q", out)

			payload, ok := launcherEntryPayload(out)
			assert.Assert(t, ok)
			assert.Equal(t, stringutil.Base64Decode(payload),
				"python -m sglang.launch_server --nnodes 2")
		})
	}
}

// TestUpdateMetadataSkipsInfera pins the early return: the IDEP extraPodSpec is
// a bare core/v1 PodSpec, so a metadata block written there is pruned by the
// CRD schema. normalizeInferaIDEP carries labels and annotations on the slot's
// podLabels and podAnnotations fields instead.
func TestUpdateMetadataSkipsInfera(t *testing.T) {
	workload := newInferaWorkload([]string{common.DynamoRoleFrontend}, nil, []int{1})
	obj := inferaObject(nil)

	assert.NilError(t, updateMetadata(workload, obj, inferaResourceSpec(0), 0))

	_, found, err := jobutils.NestedMap(obj.Object,
		[]string{"spec", "services", "role0", "extraPodSpec", "metadata"})
	assert.NilError(t, err)
	assert.Equal(t, found, false)

	// Control: the same call on a kind that does sync metadata writes one, so
	// the absence above is the guard and not an unresolvable path.
	pytorch := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "pyt"},
		Spec: v1.WorkloadSpec{
			GroupVersionKind: v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: common.DefaultVersion},
			Resources:        []v1.WorkloadResource{{Replica: 1}},
		},
	}
	pytObj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"template": map[string]interface{}{}},
	}}
	pytSpec := v1.ResourceSpec{PrePaths: []string{"spec"}, TemplatePaths: []string{"template"}}
	assert.NilError(t, updateMetadata(pytorch, pytObj, pytSpec, 0))
	_, found, err = jobutils.NestedMap(pytObj.Object, []string{"spec", "template", "metadata", "labels"})
	assert.NilError(t, err)
	assert.Equal(t, found, true)
}

func TestNormalizeInferaIDEPCarriesUserAccountOnPodAnnotations(t *testing.T) {
	workload := newInferaWorkload([]string{common.DynamoRoleFrontend, common.DynamoRolePrefill}, nil, []int{1, 1})
	v1.SetAnnotation(workload, v1.UserAccountAnnotation, "leiwei12")
	v1.SetAnnotation(workload, v1.UserNameAnnotation, "Wei, Lei")
	obj := inferaObject(nil, nil)

	assert.NilError(t, normalizeInferaIDEP(obj, workload))

	services, found, err := jobutils.NestedMap(obj.Object, []string{"spec", "services"})
	assert.NilError(t, err)
	assert.Assert(t, found)
	for _, slotKey := range []string{"role0", "role1"} {
		slot := services[slotKey].(map[string]interface{})
		annos, ok := slot["podAnnotations"].(map[string]interface{})
		assert.Assert(t, ok, slotKey)
		assert.Equal(t, annos[v1.UserAccountAnnotation], "leiwei12", slotKey)
		assert.Equal(t, annos[v1.UserNameAnnotation], "Wei, Lei", slotKey)
	}
}

func TestUpdateCICDProxy_AddChangeRemove(t *testing.T) {
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind} {
		t.Run(kind, func(t *testing.T) {
			r, w, parent, rt := proxyDispatcherFixture(t, kind, true)
			obj, err := r.generateK8sObject(context.Background(), w, nil)
			assert.NilError(t, err)
			steps := []map[string]string{
				{common.ProxyUrl: "http://new-proxy.example.com:3128", common.ProxyCredentialSecret: "replacement-auth", common.NoProxy: "localhost,192.0.2.0/24"},
				{common.ProxyUrl: "http://new-proxy.example.com:3128", common.NoProxy: "localhost"},
				{common.ProxyUrl: "http://proxy.example.com:3128", common.NoProxy: ""},
				{common.ProxyUrl: "http://proxy.example.com:3128"},
				{common.ProxyUrl: ""},
				{},
			}
			for _, env := range steps {
				for _, key := range commonworkload.CICDProxyEnvKeys() {
					delete(parent.Spec.Env, key)
				}
				for key, value := range env {
					parent.Spec.Env[key] = value
				}
				derived := cicdProxyWorkload(w, parent, obj)
				if kind == common.CICDScaleRunnerSetKind {
					assert.NilError(t, updateCICDScaleSet(obj, derived, jobutils.TestWorkspaceData, rt))
				} else {
					assert.NilError(t, updateCICDProxy(obj, parent))
					assert.NilError(t, updateCICDProxyContainerEnvs(obj, derived, parent, rt))
				}
				if env[common.ProxyUrl] == "" {
					_, exists, err := unstructured.NestedMap(obj.Object, "spec", "proxy")
					assert.NilError(t, err)
					assert.Assert(t, !exists)
					assert.Assert(t, !v1.HasAnnotation(obj, v1.CICDProxyManagedAnnotation))
				} else {
					desired, err := desiredCICDProxy(parent)
					assert.NilError(t, err)
					actual, _, err := unstructured.NestedMap(obj.Object, "spec", "proxy")
					assert.NilError(t, err)
					assert.DeepEqual(t, actual, desired)
				}
				noProxy, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "proxy", "noProxy")
				assert.NilError(t, err)
				containers, _, err := getContainers(w, obj, rt.Spec.ResourceSpecs[0])
				assert.NilError(t, err)
				for _, entry := range containers {
					actual, _, err := unstructured.NestedSlice(entry.(map[string]interface{}), "env")
					assert.NilError(t, err)
					for _, key := range commonworkload.CICDProxyEnvKeys() {
						value, present := env[key]
						if key == common.NoProxy && env[common.ProxyUrl] != "" {
							value, present = strings.Join(noProxy, ","), true
						}
						if present {
							assert.Assert(t, findEnv(actual, key, value))
						} else {
							for _, item := range actual {
								assert.Assert(t, item.(map[string]interface{})["name"] != key)
							}
						}
					}
				}
				assert.Assert(t, commonworkload.IsCICDProxyManaged(parent))
			}
		})
	}
}

func TestUpdateCICDProxy_UnmanagedTemplate(t *testing.T) {
	for _, kind := range []string{common.CICDScaleRunnerSetKind, common.CICDEphemeralRunnerKind} {
		t.Run(kind, func(t *testing.T) {
			_, _, source, _ := proxyDispatcherFixture(t, kind, false)
			custom := map[string]interface{}{"https": map[string]interface{}{"url": "http://custom.example.com"}, "customField": "preserved"}
			obj := &unstructured.Unstructured{Object: map[string]interface{}{"kind": kind, "spec": map[string]interface{}{"proxy": custom}}}
			v1.RemoveAnnotation(source, v1.CICDProxyManagedAnnotation)
			before := obj.DeepCopy()
			assert.NilError(t, updateCICDProxy(obj, source))
			assert.DeepEqual(t, obj.Object, before.Object)
			obj.SetAnnotations(map[string]string{v1.CICDProxyManagedAnnotation: v1.TrueStr})
			before = obj.DeepCopy()
			assert.NilError(t, updateCICDProxy(obj, source))
			assert.DeepEqual(t, obj.Object, before.Object)
			obj.SetAnnotations(nil)
			v1.SetAnnotation(source, v1.CICDProxyManagedAnnotation, v1.TrueStr)
			source.Spec.Env = map[string]string{common.NoProxy: "localhost"}
			before = obj.DeepCopy()
			assert.NilError(t, updateCICDProxy(obj, source))
			assert.DeepEqual(t, obj.Object, before.Object)
			source.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
			assert.NilError(t, updateCICDProxy(obj, source))
			assert.Equal(t, v1.GetAnnotation(obj, v1.CICDProxyManagedAnnotation), v1.TrueStr)
			delete(source.Spec.Env, common.ProxyUrl)
			assert.NilError(t, updateCICDProxy(obj, source))
			_, found, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", "proxy")
			assert.NilError(t, err)
			assert.Assert(t, !found)
		})
	}
}

func TestConstrainCICDListener_PinsListenerToTheWorkspace(t *testing.T) {
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.Workspace = "control-plan-cicd"

	obj := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	assert.NilError(t, constrainCICDListener(obj, workload))

	// listenerTemplate is a PodTemplateSpec: the API server rejects the whole
	// object if the affinity arrives without the containers a PodSpec requires.
	containers, found, err := unstructured.NestedSlice(obj.Object, "spec", "listenerTemplate", "spec", "containers")
	assert.NilError(t, err)
	assert.Assert(t, found && len(containers) > 0, "listenerTemplate.spec.containers is required")
	assert.Equal(t, containers[0].(map[string]interface{})["name"], cicdListenerContainer)

	terms, found, err := unstructured.NestedSlice(obj.Object, "spec", "listenerTemplate", "spec",
		"affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	assert.NilError(t, err)
	assert.Assert(t, found, "the listener must carry a node affinity of its own")

	// The listener is not part of the pod spec the rest of the dispatch writes,
	// so an unconstrained one lands anywhere in the cluster.
	rendered := fmt.Sprintf("%v", terms)
	assert.Assert(t, strings.Contains(rendered, v1.WorkspaceIdLabel),
		"expected the workspace label in %s", rendered)
	assert.Assert(t, strings.Contains(rendered, workload.Spec.Workspace),
		"expected the workspace id in %s", rendered)

	assert.NilError(t, constrainCICDListener(obj, workload))
	reconciledTerms, found, err := unstructured.NestedSlice(obj.Object, "spec", "listenerTemplate", "spec",
		"affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	assert.NilError(t, err)
	assert.Assert(t, found)
	assert.Equal(t, len(reconciledTerms), len(terms), "reconciling the listener twice must not grow its affinity")
	assert.DeepEqual(t, reconciledTerms, terms)
}

func TestConstrainCICDListener_ConfinesEveryTemplateTerm(t *testing.T) {
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.Workspace = "ws-1"
	workload.Spec.CustomerLabels = nil
	path := []string{"spec", "listenerTemplate", "spec",
		"affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"}
	// A listenerTemplate that already carries several ORed terms, one of them naming
	// another workspace.
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	assert.NilError(t, jobutils.SetNestedField(obj.Object, []interface{}{
		term(expr("example.com/pool", "In", "pool-0")),
		term(expr("example.com/pool", "In", "pool-1"), expr(v1.WorkspaceIdLabel, "In", "ws-2")),
	}, path))
	assert.NilError(t, constrainCICDListener(obj, workload))
	terms, _, err := jobutils.NestedSlice(obj.Object, path)
	assert.NilError(t, err)
	assert.Equal(t, len(terms), 2)
	for pool := 0; pool < 2; pool++ {
		p := "pool-" + strconv.Itoa(pool)
		labels := map[string]string{"example.com/pool": p}
		assert.Assert(t, !schedulable(t, terms, labels), "%s without workspace", p)
		labels[v1.WorkspaceIdLabel] = "ws-2"
		assert.Assert(t, !schedulable(t, terms, labels), "%s in ws-2", p)
		labels[v1.WorkspaceIdLabel] = "ws-1"
		assert.Assert(t, schedulable(t, terms, labels), "%s in ws-1", p)
	}
	// Reconciling again neither grows nor changes the terms.
	before := obj.DeepCopy()
	assert.NilError(t, constrainCICDListener(obj, workload))
	assert.DeepEqual(t, obj.Object, before.Object)
}

// The cluster's registry host aliases go into every Pod the platform creates there, on a
// virtual kubelet as on a kubelet, after any the template already has.
func TestInitializeObjectAddsTheClustersHostAliases(t *testing.T) {
	viper.Set("save_image.clusters", []map[string]any{{
		"cluster": "edge",
		"host_aliases": []map[string]any{
			{"ip": "10.0.0.5", "hostnames": []string{"registry.example.com"}},
		},
	}})
	t.Cleanup(func() { commonconfig.UnsetValue("save_image.clusters") })

	obj, workload, spec := externalAuthoringPod()
	workload.Labels[v1.ClusterIdLabel] = "edge"
	workload.Spec.Resources = []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi"}}
	path := podSpecPath(workload, &spec, "hostAliases")
	assert.NilError(t, unstructured.SetNestedSlice(obj.Object, []interface{}{
		map[string]interface{}{"ip": "10.0.0.1", "hostnames": []interface{}{"keep.example.com"}},
	}, path...))
	assert.NilError(t, initializeObject(obj, workload, nil, &spec, 0))

	got, _, err := unstructured.NestedSlice(obj.Object, path...)
	assert.NilError(t, err)
	assert.DeepEqual(t, []interface{}{
		map[string]interface{}{"ip": "10.0.0.1", "hostnames": []interface{}{"keep.example.com"}},
		map[string]interface{}{"ip": "10.0.0.5", "hostnames": []interface{}{"registry.example.com"}},
	}, got)

	// Another cluster gets none.
	obj, workload, spec = externalAuthoringPod()
	workload.Labels[v1.ClusterIdLabel] = "other"
	workload.Spec.Resources = []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi"}}
	assert.NilError(t, initializeObject(obj, workload, nil, &spec, 0))
	_, found, _ := unstructured.NestedSlice(obj.Object, podSpecPath(workload, &spec, "hostAliases")...)
	assert.Assert(t, !found)
}

func TestModifyHostAliasesRefusesUnreadableSettings(t *testing.T) {
	viper.Set("save_image.clusters", "not a list")
	t.Cleanup(func() { commonconfig.UnsetValue("save_image.clusters") })
	obj, workload, spec := externalAuthoringPod()
	assert.Assert(t, modifyHostAliases(obj, workload, podSpecPath(workload, &spec, "hostAliases")) != nil)
}

// activeDeadlineCase renders a workload of one kind through generateK8sObject
// and returns the pod spec activeDeadlineSeconds of its first resource spec.
type activeDeadlineCase struct {
	kind     string
	template string
	rt       *v1.ResourceTemplate
}

var activeDeadlineCases = map[string]activeDeadlineCase{
	common.PytorchJobKind: {common.PytorchJobKind, TestPytorchJobTemplateConfig, jobutils.TestPytorchResourceTemplate},
	common.JobKind:        {common.JobKind, TestJobTemplateConfig, jobutils.TestJobResourceTemplate},
	common.SandboxKind:    {common.SandboxKind, TestSandboxConfig, jobutils.TestSandboxResourceTemplate},
	common.DeploymentKind: {common.DeploymentKind, TestDeploymentTemplateConfig, jobutils.TestDeploymentResourceTemplate},
}

func renderActiveDeadline(t *testing.T, c activeDeadlineCase, mutate func(*v1.Workload)) (int64, bool) {
	t.Helper()
	commonconfig.SetValue("net.rdma_name", "rdma/hca")
	defer commonconfig.SetValue("net.rdma_name", "")
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.Workspace = workspace.Name
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: c.kind}
	if c.kind == common.DeploymentKind {
		workload.Spec.GroupVersionKind.Group = "apps"
	}
	if c.kind == common.SandboxKind {
		workload.Spec.GroupVersionKind.Version = common.DefaultVersion
		workload.Spec.JobPort = 0
		workload.Spec.EntryPoints = nil
		workload.Spec.Resources[0].RdmaResource = ""
		workload.Spec.Env[sandboxAuthPublicKeyEnvName] = "test-public-key"
	}
	if mutate != nil {
		mutate(workload)
	}
	configmap, err := parseConfigmap(c.template)
	assert.NilError(t, err)
	metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	adminClient := fake.NewClientBuilder().WithObjects(configmap, c.rt, workspace).WithScheme(scheme).Build()
	r := DispatcherReconciler{Client: adminClient}
	obj, err := r.generateK8sObject(context.Background(), workload, nil)
	assert.NilError(t, err)
	path := podSpecPath(workload, &c.rt.Spec.ResourceSpecs[0], "activeDeadlineSeconds")
	v, found, err := jobutils.NestedInt64(obj.Object, path)
	assert.NilError(t, err)
	return v, found
}

func TestActiveDeadlineFromTimeoutPerKind(t *testing.T) {
	tests := []struct {
		kind string
		want bool
	}{
		{common.PytorchJobKind, true},
		{common.JobKind, true},
		{common.SandboxKind, true},
		// A Deployment's pods are a long-running service, and the API server
		// refuses activeDeadlineSeconds in its pod template.
		{common.DeploymentKind, false},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			v, found := renderActiveDeadline(t, activeDeadlineCases[tt.kind], func(w *v1.Workload) {
				w.Spec.Timeout = pointer.Int(180000)
			})
			assert.Equal(t, found, tt.want)
			if tt.want {
				assert.Equal(t, v, int64(180000))
			}
		})
	}
}

func TestActiveDeadlineAbsentWithoutTimeout(t *testing.T) {
	for _, kind := range []string{common.PytorchJobKind, common.JobKind, common.SandboxKind} {
		t.Run(kind, func(t *testing.T) {
			for _, timeout := range []*int{nil, pointer.Int(0)} {
				_, found := renderActiveDeadline(t, activeDeadlineCases[kind], func(w *v1.Workload) {
					w.Spec.Timeout = timeout
				})
				assert.Equal(t, found, false)
			}
		})
	}
}

// A redispatched workload keeps the timeout as written: the workload timeout is
// fixed and counted from the first start, so the pod value stays an upper bound.
func TestActiveDeadlineOnFailoverKeepsTheTimeout(t *testing.T) {
	v, found := renderActiveDeadline(t, activeDeadlineCases[common.PytorchJobKind], func(w *v1.Workload) {
		w.Spec.Timeout = pointer.Int(86400)
		v1.SetLabel(w, v1.WorkloadDispatchCntLabel, "3")
		w.Status.StartTime = &metav1.Time{Time: time.Now().UTC().Add(-10 * time.Hour)}
	})
	assert.Equal(t, found, true)
	assert.Equal(t, v, int64(86400))
}

func TestModifyActiveDeadlineKinds(t *testing.T) {
	path := []string{"spec", "template", "spec", "activeDeadlineSeconds"}
	tests := []struct {
		kind string
		want bool
	}{
		{common.AuthoringKind, true},
		{common.PytorchJobKind, true},
		{common.UnifiedJobKind, true},
		{common.TorchFTKind, true},
		{common.JobKind, true},
		{common.MonarchClient, true},
		{common.SandboxKind, true},
		{common.DeploymentKind, false},
		{common.StatefulSetKind, false},
		{common.CICDGithubRunnerKind, false},
		{common.CICDScaleRunnerSetKind, false},
		{common.CICDEphemeralRunnerKind, false},
		{common.DynamoDeploymentKind, false},
		{common.InferaDeploymentKind, false},
		{common.MonarchMesh, false},
		{common.RayJobKind, false},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			w := &v1.Workload{}
			w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: tt.kind}
			w.Spec.Timeout = pointer.Int(3600)
			obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
			assert.NilError(t, modifyActiveDeadline(obj, w, path))
			v, found, err := jobutils.NestedInt64(obj.Object, path)
			assert.NilError(t, err)
			assert.Equal(t, found, tt.want)
			if tt.want {
				assert.Equal(t, v, int64(3600))
			}
		})
	}
}

func TestModifyActiveDeadlineExistingValue(t *testing.T) {
	path := []string{"spec", "template", "spec", "activeDeadlineSeconds"}
	tests := []struct {
		name     string
		existing interface{}
		want     int64
	}{
		{"smaller int64 is kept", int64(600), 600},
		{"smaller float from yaml is kept", float64(600), 600},
		{"equal is kept", int64(3600), 3600},
		{"larger is lowered to the timeout", int64(7200), 3600},
		{"larger float from yaml is lowered", float64(7200), 3600},
		{"zero is replaced", int64(0), 3600},
		{"non-number is replaced", "600", 3600},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &v1.Workload{}
			w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.JobKind}
			w.Spec.Timeout = pointer.Int(3600)
			obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
			assert.NilError(t, jobutils.SetNestedField(obj.Object, tt.existing, path))
			assert.NilError(t, modifyActiveDeadline(obj, w, path))
			got, _, _ := jobutils.NestedField(obj.Object, path)
			n, ok := toPositiveInt64(got)
			assert.Equal(t, ok, true)
			assert.Equal(t, n, tt.want)
		})
	}
}

// Without a timeout a value set by the template is left alone.
func TestModifyActiveDeadlineNoTimeoutKeepsTemplateValue(t *testing.T) {
	path := []string{"spec", "template", "spec", "activeDeadlineSeconds"}
	w := &v1.Workload{}
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.JobKind}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	assert.NilError(t, jobutils.SetNestedField(obj.Object, int64(600), path))
	assert.NilError(t, modifyActiveDeadline(obj, w, path))
	v, _, _ := jobutils.NestedInt64(obj.Object, path)
	assert.Equal(t, v, int64(600))
}

var affinityTestPath = []string{"spec", "template", "spec", "affinity", "nodeAffinity",
	"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"}

func expr(key, op string, values ...string) interface{} {
	vals := make([]interface{}, 0, len(values))
	for _, v := range values {
		vals = append(vals, v)
	}
	return map[string]interface{}{"key": key, "operator": op, "values": vals}
}

func term(exprs ...interface{}) interface{} {
	return map[string]interface{}{"matchExpressions": append([]interface{}{}, exprs...)}
}

// injectedTerms stands in for terms another layer already wrote into the pod template:
// each confines the pod to a pool of nodes, and the terms are ORed with each other.
func injectedTerms(n int) []interface{} {
	terms := make([]interface{}, 0, n)
	for i := 0; i < n; i++ {
		terms = append(terms, term(
			expr("example.com/pool", "In", "pool-"+strconv.Itoa(i)),
			expr("example.com/lease-end", "Gt", "100"),
		))
	}
	return terms
}

func affinityObject(terms []interface{}) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	if terms != nil {
		_ = jobutils.SetNestedField(obj.Object, terms, affinityTestPath)
	}
	return obj
}

func affinityWorkload(workspace string, labels map[string]string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", Annotations: map[string]string{}}}
	w.Spec.Workspace = workspace
	w.Spec.CustomerLabels = labels
	return w
}

func renderedTerms(t *testing.T, obj *unstructured.Unstructured) []interface{} {
	terms, _, err := jobutils.NestedSlice(obj.Object, affinityTestPath)
	assert.NilError(t, err)
	return terms
}

// exprMatches evaluates one node selector requirement against node labels the way the
// scheduler does for the operators used here.
func exprMatches(t *testing.T, raw interface{}, labels map[string]string) bool {
	e := raw.(map[string]interface{})
	key := e["key"].(string)
	var values []string
	if vs, ok := e["values"].([]interface{}); ok {
		for _, v := range vs {
			values = append(values, v.(string))
		}
	}
	val, has := labels[key]
	switch e["operator"] {
	case "In":
		for _, v := range values {
			if has && v == val {
				return true
			}
		}
		return false
	case "NotIn":
		for _, v := range values {
			if has && v == val {
				return false
			}
		}
		return true
	case "Gt":
		got, err1 := strconv.ParseInt(val, 10, 64)
		want, err2 := strconv.ParseInt(values[0], 10, 64)
		return has && err1 == nil && err2 == nil && got > want
	}
	t.Fatalf("unexpected operator %v", e["operator"])
	return false
}

// schedulable reports whether a node with these labels satisfies the required node
// affinity: terms are ORed, the expressions inside a term are ANDed.
func schedulable(t *testing.T, terms []interface{}, labels map[string]string) bool {
	if len(terms) == 0 {
		return true
	}
	for _, raw := range terms {
		exprs, _ := raw.(map[string]interface{})["matchExpressions"].([]interface{})
		ok := true
		for _, e := range exprs {
			if !exprMatches(t, e, labels) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func node(name, workspace, pool, leaseEnd string, extra map[string]string) map[string]string {
	labels := map[string]string{v1.K8sHostName: name, "example.com/pool": pool, "example.com/lease-end": leaseEnd}
	if workspace != "" {
		labels[v1.WorkspaceIdLabel] = workspace
	}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

func TestRequiredAffinityWithoutCustomerLabelsIsUnchanged(t *testing.T) {
	// No template terms: one term with the workspace confinement.
	obj := affinityObject(nil)
	assert.NilError(t, modifyRequiredNodeAffinity(obj, affinityWorkload("ws-1", nil), affinityTestPath))
	assert.DeepEqual(t, renderedTerms(t, obj), []interface{}{
		term(expr(v1.WorkspaceIdLabel, "In", "ws-1")),
	})

	// Several template terms: every term gains the workspace confinement, since the
	// terms are ORed and one without it would reach any workspace's nodes.
	obj = affinityObject(injectedTerms(3))
	assert.NilError(t, modifyRequiredNodeAffinity(obj, affinityWorkload("ws-1", nil), affinityTestPath))
	want := injectedTerms(3)
	for i := range want {
		m := want[i].(map[string]interface{})
		m["matchExpressions"] = append(m["matchExpressions"].([]interface{}),
			expr(v1.WorkspaceIdLabel, "In", "ws-1"))
	}
	assert.DeepEqual(t, renderedTerms(t, obj), want)

	// Default workspace and no labels: nothing to add, the template is left alone.
	obj = affinityObject(injectedTerms(2))
	assert.NilError(t, modifyRequiredNodeAffinity(obj, affinityWorkload("default", nil), affinityTestPath))
	assert.DeepEqual(t, renderedTerms(t, obj), injectedTerms(2))
}

func TestRequiredAffinityOnlyCustomerLabels(t *testing.T) {
	obj := affinityObject(nil)
	w := affinityWorkload("default", map[string]string{"example.com/gpu-model": "model-a"})
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	assert.DeepEqual(t, renderedTerms(t, obj), []interface{}{
		term(expr("example.com/gpu-model", "In", "model-a")),
	})
}

func TestRequiredAffinityCustomerLabelsWithOneInjectedTerm(t *testing.T) {
	obj := affinityObject(injectedTerms(1))
	w := affinityWorkload("ws-1", map[string]string{"example.com/gpu-model": "model-a"})
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	want := injectedTerms(1)
	first := want[0].(map[string]interface{})
	first["matchExpressions"] = append(first["matchExpressions"].([]interface{}),
		expr(v1.WorkspaceIdLabel, "In", "ws-1"), expr("example.com/gpu-model", "In", "model-a"))
	assert.DeepEqual(t, renderedTerms(t, obj), want)
}

func TestRequiredAffinityCustomerLabelsWithSeveralInjectedTerms(t *testing.T) {
	obj := affinityObject(injectedTerms(3))
	w := affinityWorkload("ws-1", map[string]string{"example.com/gpu-model": "model-a"})
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	terms := renderedTerms(t, obj)
	assert.Equal(t, len(terms), 3)
	want := injectedTerms(3)
	for i := range want {
		m := want[i].(map[string]interface{})
		m["matchExpressions"] = append(m["matchExpressions"].([]interface{}),
			expr(v1.WorkspaceIdLabel, "In", "ws-1"), expr("example.com/gpu-model", "In", "model-a"))
	}
	assert.DeepEqual(t, terms, want)

	// A node outside the label is rejected whichever term it would match.
	other := map[string]string{"example.com/gpu-model": "model-b"}
	same := map[string]string{"example.com/gpu-model": "model-a"}
	for pool := 1; pool < 3; pool++ {
		p := "pool-" + strconv.Itoa(pool)
		assert.Assert(t, !schedulable(t, terms, node("node-x", "ws-1", p, "200", other)), p)
		assert.Assert(t, schedulable(t, terms, node("node-x", "ws-1", p, "200", same)), p)
	}
}

func TestRequiredAffinityHostnamePinHoldsAcrossInjectedTerms(t *testing.T) {
	obj := affinityObject(injectedTerms(3))
	w := affinityWorkload("ws-1", map[string]string{v1.K8sHostName: "node-b"})
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	terms := renderedTerms(t, obj)

	// node-a is in an injected pool and has lease left, but the user pinned node-b.
	for pool := 0; pool < 3; pool++ {
		p := "pool-" + strconv.Itoa(pool)
		assert.Assert(t, !schedulable(t, terms, node("node-a", "ws-1", p, "200", nil)), p)
	}
	// node-b still schedules through any injected pool, inside the workspace only.
	for pool := 0; pool < 3; pool++ {
		p := "pool-" + strconv.Itoa(pool)
		assert.Assert(t, schedulable(t, terms, node("node-b", "ws-1", p, "200", nil)), p)
		assert.Assert(t, !schedulable(t, terms, node("node-b", "", p, "200", nil)), p)
		assert.Assert(t, !schedulable(t, terms, node("node-b", "ws-2", p, "200", nil)), p)
	}
	// The injected constraints still hold for the pinned node.
	assert.Assert(t, !schedulable(t, terms, node("node-b", "ws-1", "pool-9", "200", nil)))
	assert.Assert(t, !schedulable(t, terms, node("node-b", "ws-1", "pool-1", "50", nil)))

	// specified/excluded nodes keys are rewritten to hostname In / NotIn in every term.
	obj = affinityObject(injectedTerms(2))
	w = affinityWorkload("default", map[string]string{common.ExcludedNodes: "node-a node-c"})
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	terms = renderedTerms(t, obj)
	assert.Assert(t, !schedulable(t, terms, node("node-a", "", "pool-1", "200", nil)))
	assert.Assert(t, schedulable(t, terms, node("node-b", "", "pool-1", "200", nil)))

	// A preferred (non-required) hostname choice adds no required expression anywhere.
	obj = affinityObject(injectedTerms(2))
	w = affinityWorkload("default", map[string]string{v1.K8sHostName: "node-b"})
	w.Annotations[v1.NodesAffinityAnnotation] = common.NodesAffinityPreferred
	assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
	assert.DeepEqual(t, renderedTerms(t, obj), injectedTerms(2))
}

func TestRequiredAffinityWorkspaceHoldsAcrossInjectedTerms(t *testing.T) {
	for _, labels := range []map[string]string{nil, {"example.com/gpu-model": "model-a"}} {
		obj := affinityObject(injectedTerms(3))
		assert.NilError(t, modifyRequiredNodeAffinity(obj, affinityWorkload("ws-1", labels), affinityTestPath))
		terms := renderedTerms(t, obj)
		assert.Equal(t, len(terms), 3)
		// Whichever injected term a node matches, it must be in ws-1: a node without the
		// workspace label or in another workspace is rejected.
		for pool := 0; pool < 3; pool++ {
			p := "pool-" + strconv.Itoa(pool)
			extra := map[string]string{"example.com/gpu-model": "model-a"}
			assert.Assert(t, schedulable(t, terms, node("node-a", "ws-1", p, "200", extra)), p)
			assert.Assert(t, !schedulable(t, terms, node("node-a", "", p, "200", extra)), p)
			assert.Assert(t, !schedulable(t, terms, node("node-a", "ws-2", p, "200", extra)), p)
		}
	}
}

var preferredAffinityTestPath = []string{"spec", "template", "spec", "affinity", "nodeAffinity",
	"preferredDuringSchedulingIgnoredDuringExecution"}

// describeExprs flattens the matchExpressions of terms into sorted "key operator values" lines.
func describeExprs(terms []interface{}) []string {
	var out []string
	for _, raw := range terms {
		exprs, _ := raw.(map[string]interface{})["matchExpressions"].([]interface{})
		for _, e := range exprs {
			m := e.(map[string]interface{})
			out = append(out, fmt.Sprintf("%v %v %v", m["key"], m["operator"], m["values"]))
		}
	}
	sort.Strings(out)
	return out
}

// describePreferred renders preferred terms as "weight key operator values" lines in order.
func describePreferred(terms []interface{}) []string {
	var out []string
	for _, raw := range terms {
		m := raw.(map[string]interface{})
		exprs, _ := m["preference"].(map[string]interface{})["matchExpressions"].([]interface{})
		for _, e := range exprs {
			expression := e.(map[string]interface{})
			out = append(out, fmt.Sprintf("%v %v %v %v", m["weight"],
				expression["key"], expression["operator"], expression["values"]))
		}
	}
	return out
}

// Excluded nodes are a required NotIn term unless the workload asks for preferred affinity, in
// which case they become a preferred NotIn term and no required term is built for them.
func TestNodeAffinityExcludedNodes(t *testing.T) {
	required, empty, preferred, unknown := common.NodesAffinityRequired, "", common.NodesAffinityPreferred, "other"
	const (
		native        = ""
		claimPath     = "claim"
		schedulerPath = v1.ExternalPlacementKubeScheduler
	)
	hostname := v1.K8sHostName
	excludedHard := hostname + " NotIn [node-a node-b]"
	excludedSoft := "100 " + hostname + " NotIn [node-a node-b]"
	tests := []struct {
		name          string
		affinity      *string // nil: annotation absent
		labels        map[string]string
		placement     string
		wantRequired  []string
		wantPreferred []string
	}{
		{
			name:         "annotation absent keeps the hard term",
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			wantRequired: []string{excludedHard},
		},
		{
			name:         "required keeps the hard term",
			affinity:     &required,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			wantRequired: []string{excludedHard},
		},
		{
			// The API writes an empty annotation when no nodesAffinity was requested.
			name:         "empty annotation keeps the hard term",
			affinity:     &empty,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			wantRequired: []string{excludedHard},
		},
		{
			name:         "unrecognised value keeps the hard term",
			affinity:     &unknown,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			wantRequired: []string{excludedHard},
		},
		{
			name:          "preferred turns excluded nodes into a preferred term",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			wantPreferred: []string{excludedSoft},
		},
		{
			name:          "preferred with one hostname",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a"},
			wantPreferred: []string{"100 " + hostname + " NotIn [node-a]"},
		},
		{
			name:          "preferred with several hostnames keeps all of them",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b node-c"},
			wantPreferred: []string{"100 " + hostname + " NotIn [node-a node-b node-c]"},
		},
		{
			name:         "preferred does not soften other customer labels",
			affinity:     &preferred,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b", "example.com/gpu-model": "model-a"},
			wantRequired: []string{"example.com/gpu-model In [model-a]"},
			wantPreferred: []string{
				excludedSoft,
			},
		},
		{
			name:     "preferred with specified and excluded nodes",
			affinity: &preferred,
			labels: map[string]string{
				common.SpecifiedNodes: "node-c node-d",
				common.ExcludedNodes:  "node-a node-b",
			},
			wantPreferred: []string{"100 " + hostname + " In [node-c node-d]", excludedSoft},
		},
		{
			name:     "required with specified and excluded nodes keeps both hard terms",
			affinity: &required,
			labels: map[string]string{
				common.SpecifiedNodes: "node-c node-d",
				common.ExcludedNodes:  "node-a node-b",
			},
			wantRequired: []string{hostname + " In [node-c node-d]", excludedHard},
		},
		{
			name:          "preferred on the kube-scheduler path",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			placement:     schedulerPath,
			wantPreferred: []string{excludedSoft},
		},
		{
			name:         "absent on the kube-scheduler path keeps the hard term",
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			placement:    schedulerPath,
			wantRequired: []string{excludedHard},
		},
		{
			name:         "required on the kube-scheduler path keeps the hard term",
			affinity:     &required,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			placement:    schedulerPath,
			wantRequired: []string{excludedHard},
		},
		{
			// Only the provider-approved nodes constrain the pod; user hostnames are dropped.
			name:         "preferred on the claim path adds no user hostname term",
			affinity:     &preferred,
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			placement:    claimPath,
			wantRequired: []string{hostname + " In [vk-approved]"},
		},
		{
			name:         "absent on the claim path drops the user hostname term",
			labels:       map[string]string{common.ExcludedNodes: "node-a node-b"},
			placement:    claimPath,
			wantRequired: []string{hostname + " In [vk-approved]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := affinityWorkload(corev1.NamespaceDefault, tt.labels)
			if tt.affinity != nil {
				w.Annotations[v1.NodesAffinityAnnotation] = *tt.affinity
			}
			switch tt.placement {
			case claimPath:
				w.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "claim-1",
					Placements: []v1.WorkloadExternalPlacement{{NodeName: "vk-approved"}}}
			case schedulerPath:
				w.Status.ExternalExecution = &v1.WorkloadExternalExecution{PlacementMode: schedulerPath}
			}
			obj := affinityObject(nil)
			assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
			// The same condition initializeObject uses to build the preferred terms.
			if v1.IsRetryingOnOriginal(w) || v1.GetNodesAffinity(w) == common.NodesAffinityPreferred {
				assert.NilError(t, modifyPreferredNodeAffinity(obj, w, preferredAffinityTestPath))
			}
			assert.DeepEqual(t, describeExprs(renderedTerms(t, obj)), tt.wantRequired)
			gotPreferred, _, err := jobutils.NestedSlice(obj.Object, preferredAffinityTestPath)
			assert.NilError(t, err)
			assert.DeepEqual(t, describePreferred(gotPreferred), tt.wantPreferred)
		})
	}
}

// A retry on the original nodes prefers the previous dispatch nodes unless specified nodes
// are preferred instead. Without preferred affinity the excluded nodes stay a required term and
// get no preferred term; with preferred affinity they become a preferred term next to the
// previous-nodes preference rather than replacing it.
func TestNodeAffinityExcludedNodesWithRetryOnOriginal(t *testing.T) {
	required, empty, preferred := common.NodesAffinityRequired, "", common.NodesAffinityPreferred
	hostname := v1.K8sHostName
	excludedHard := hostname + " NotIn [node-a node-b]"
	excludedSoft := "100 " + hostname + " NotIn [node-a node-b]"
	previous := "100 " + hostname + " In [node-p node-q]"
	specified := "100 " + hostname + " In [node-c node-d]"
	tests := []struct {
		name          string
		affinity      *string // nil: annotation absent
		labels        map[string]string
		dispatchCnt   string
		wantRequired  []string
		wantPreferred []string
	}{
		{
			name:          "absent keeps the hard term and prefers the previous nodes",
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			dispatchCnt:   "1",
			wantRequired:  []string{excludedHard},
			wantPreferred: []string{previous},
		},
		{
			name:          "empty keeps the hard term and prefers the previous nodes",
			affinity:      &empty,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			dispatchCnt:   "1",
			wantRequired:  []string{excludedHard},
			wantPreferred: []string{previous},
		},
		{
			name:          "required keeps the hard term and prefers the previous nodes",
			affinity:      &required,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			dispatchCnt:   "1",
			wantRequired:  []string{excludedHard},
			wantPreferred: []string{previous},
		},
		{
			name:          "preferred with excluded nodes only keeps the previous-nodes preference",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			dispatchCnt:   "1",
			wantPreferred: []string{previous, excludedSoft},
		},
		{
			name:          "preferred with excluded nodes only and no previous dispatch",
			affinity:      &preferred,
			labels:        map[string]string{common.ExcludedNodes: "node-a node-b"},
			dispatchCnt:   "0",
			wantPreferred: []string{excludedSoft},
		},
		{
			// The specified nodes are what the workload asks to run on; they stay the preference.
			name:     "preferred with specified and excluded nodes prefers the specified nodes",
			affinity: &preferred,
			labels: map[string]string{
				common.SpecifiedNodes: "node-c node-d",
				common.ExcludedNodes:  "node-a node-b",
			},
			dispatchCnt:   "1",
			wantPreferred: []string{specified, excludedSoft},
		},
		{
			name:          "preferred with specified nodes only prefers the specified nodes",
			affinity:      &preferred,
			labels:        map[string]string{common.SpecifiedNodes: "node-c node-d"},
			dispatchCnt:   "1",
			wantPreferred: []string{specified},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := affinityWorkload(corev1.NamespaceDefault, tt.labels)
			w.Annotations[v1.RetryOnOriginalNodesAnnotation] = v1.TrueStr
			if tt.affinity != nil {
				w.Annotations[v1.NodesAffinityAnnotation] = *tt.affinity
			}
			v1.SetLabel(w, v1.WorkloadDispatchCntLabel, tt.dispatchCnt)
			w.Status.Nodes = [][]string{{"node-p", "node-q"}}
			obj := affinityObject(nil)
			assert.NilError(t, modifyRequiredNodeAffinity(obj, w, affinityTestPath))
			assert.NilError(t, modifyPreferredNodeAffinity(obj, w, preferredAffinityTestPath))
			assert.DeepEqual(t, describeExprs(renderedTerms(t, obj)), tt.wantRequired)
			got, _, err := jobutils.NestedSlice(obj.Object, preferredAffinityTestPath)
			assert.NilError(t, err)
			assert.DeepEqual(t, describePreferred(got), tt.wantPreferred)
		})
	}
}

// The preferred excluded-node term reaches the generated object through the whole dispatch
// path, not only through the two affinity helpers.
func TestCreatePytorchJobWithPreferredExcludedNodes(t *testing.T) {
	for _, affinity := range []string{"", common.NodesAffinityRequired, common.NodesAffinityPreferred} {
		workspace := jobutils.TestWorkspaceData.DeepCopy()
		workload := jobutils.TestWorkloadData.DeepCopy()
		workload.Spec.Workspace = workspace.Name
		workload.Spec.CustomerLabels = map[string]string{common.ExcludedNodes: "node1 node2"}
		if affinity != "" {
			v1.SetAnnotation(workload, v1.NodesAffinityAnnotation, affinity)
		}

		configmap, err := parseConfigmap(TestPytorchJobTemplateConfig)
		assert.NilError(t, err)
		metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
		scheme, err := genMockScheme()
		assert.NilError(t, err)
		adminClient := fake.NewClientBuilder().WithObjects(configmap,
			jobutils.TestPytorchResourceTemplate, workspace).WithScheme(scheme).Build()

		r := DispatcherReconciler{Client: adminClient}
		obj, err := r.generateK8sObject(context.Background(), workload, nil)
		assert.NilError(t, err)

		spec := &jobutils.TestPytorchResourceTemplate.Spec.ResourceSpecs[0]
		requiredPath := commonworkload.ResolvePodSpecPath(spec, workload.SpecKind(), "affinity", "nodeAffinity",
			"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
		preferredPath := commonworkload.ResolvePodSpecPath(spec, workload.SpecKind(), "affinity", "nodeAffinity",
			"preferredDuringSchedulingIgnoredDuringExecution")
		required, _, err := jobutils.NestedSlice(obj.Object, requiredPath)
		assert.NilError(t, err)
		preferred, _, err := jobutils.NestedSlice(obj.Object, preferredPath)
		assert.NilError(t, err)

		hardTerm := v1.K8sHostName + " NotIn [node1 node2]"
		if affinity == common.NodesAffinityPreferred {
			assert.Assert(t, !containsString(describeExprs(required), hardTerm), "affinity %q", affinity)
			assert.DeepEqual(t, describePreferred(preferred), []string{"100 " + v1.K8sHostName + " NotIn [node1 node2]"})
		} else {
			assert.Assert(t, containsString(describeExprs(required), hardTerm), "affinity %q", affinity)
			assert.Equal(t, len(preferred), 0, "affinity %q", affinity)
		}
	}
}

const (
	primusSafeChart = "../../../charts/primus-safe"
	envSecretName   = "sandbox-env"
)

// renderChartSandboxTemplate renders the chart's own sandbox template ConfigMap, so the test
// dispatches through the template a deployment actually installs.
func renderChartSandboxTemplate(t *testing.T, values ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	if _, err := os.Stat(primusSafeChart); err != nil {
		t.Skipf("chart not found at %s", primusSafeChart)
	}
	args := append([]string{"template", primusSafeChart, "--namespace", common.PrimusSafeNamespace,
		"--show-only", "templates/configmap/sandbox_template.yaml"}, values...)
	var stderr bytes.Buffer
	cmd := exec.Command("helm", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	assert.NilError(t, err, stderr.String())
	return string(out)
}

// dispatchSandbox renders a Sandbox workload through generateK8sObject with the
// given template and returns the object and its main container's env.
func dispatchSandbox(t *testing.T, template string, env map[string]string, extra ...*corev1.Secret) (*v1.Workload, *unstructured.Unstructured, []interface{}) {
	t.Helper()
	commonconfig.SetValue("net.rdma_name", "rdma/hca")
	t.Cleanup(func() { commonconfig.SetValue("net.rdma_name", "") })
	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.Workspace = workspace.Name
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: common.DefaultVersion, Kind: common.SandboxKind}
	workload.Spec.JobPort = 0
	workload.Spec.EntryPoints = nil
	workload.Spec.Resources[0].RdmaResource = ""
	workload.Spec.Env[sandboxAuthPublicKeyEnvName] = "test-public-key"
	for k, v := range env {
		workload.Spec.Env[k] = v
	}

	configmap, err := parseConfigmap(template)
	assert.NilError(t, err)
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	builder := fake.NewClientBuilder().WithObjects(configmap,
		jobutils.TestSandboxResourceTemplate, workspace).WithScheme(scheme)
	for _, s := range extra {
		s = s.DeepCopy()
		s.Namespace = workspace.Name
		builder = builder.WithObjects(s)
	}
	adminClient := builder.Build()
	r := DispatcherReconciler{Client: adminClient}
	obj, err := r.generateK8sObject(context.Background(), workload, nil)
	assert.NilError(t, err)
	return workload, obj, getEnvs(t, obj, workload, &jobutils.TestSandboxResourceTemplate.Spec.ResourceSpecs[0])
}

func envByName(envs []interface{}) map[string]map[string]interface{} {
	result := map[string]map[string]interface{}{}
	for _, item := range envs {
		entry := item.(map[string]interface{})
		result[entry["name"].(string)] = entry
	}
	return result
}

func mainContainer(t *testing.T, obj *unstructured.Unstructured) map[string]interface{} {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(obj.Object, "spec", "podTemplate", "spec", "containers")
	assert.NilError(t, err)
	for _, c := range containers {
		if c.(map[string]interface{})["name"] == "codeinterpreter" {
			return c.(map[string]interface{})
		}
	}
	t.Fatal("main container not found")
	return nil
}

// TestSandboxReceivesTheEnvSecretByReference dispatches a Sandbox through the chart's template
// with sandbox.env_secret set. The main container keeps the envFrom reference to the Secret in
// its own namespace; the Secret's values appear nowhere in the Workload or the dispatched
// object; and a variable the Workload sets stays an explicit env entry, which Kubernetes gives
// precedence over envFrom.
func TestSandboxReceivesTheEnvSecretByReference(t *testing.T) {
	template := renderChartSandboxTemplate(t, "--set", "sandbox.env_secret="+envSecretName)
	const sentinel = "value-that-must-stay-in-the-secret"
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: envSecretName},
		Data: map[string][]byte{"ANY_NEW_NAME": []byte(sentinel), "USER_SET_TOKEN": []byte(sentinel)}}
	workload, obj, envs := dispatchSandbox(t, template, map[string]string{"USER_SET_TOKEN": "user-value"}, secret)

	assert.Equal(t, obj.GetNamespace(), workload.Spec.Workspace)
	main := mainContainer(t, obj)
	assert.DeepEqual(t, main["envFrom"], []interface{}{
		map[string]interface{}{"secretRef": map[string]interface{}{"name": envSecretName, "optional": true}},
	})
	byName := envByName(envs)
	assert.DeepEqual(t, byName["USER_SET_TOKEN"], map[string]interface{}{"name": "USER_SET_TOKEN", "value": "user-value"})
	_, listed := byName["ANY_NEW_NAME"]
	assert.Equal(t, listed, false, "a Secret key became an explicit env entry")

	for what, v := range map[string]interface{}{"workload": workload, "dispatched object": obj.Object} {
		raw, err := json.Marshal(v)
		assert.NilError(t, err)
		assert.Assert(t, !strings.Contains(string(raw), sentinel), "the Secret's value is in the %s", what)
	}
}

// TestSandboxDefaultTemplateReferencesNoSecret: without sandbox.env_secret the dispatched
// Sandbox reads nothing from a Secret.
func TestSandboxDefaultTemplateReferencesNoSecret(t *testing.T) {
	template := renderChartSandboxTemplate(t)
	assert.Assert(t, !strings.Contains(template, "envFrom"))
	_, obj, envs := dispatchSandbox(t, template, nil)
	_, hasEnvFrom := mainContainer(t, obj)["envFrom"]
	assert.Equal(t, hasEnvFrom, false)
	for name, entry := range envByName(envs) {
		if from, ok := entry["valueFrom"].(map[string]interface{}); ok {
			_, isSecret := from["secretKeyRef"]
			assert.Equal(t, isSecret, false, "%s reads a Secret", name)
		}
	}
}

// TestSandboxEgressOnDemandEnv: a Sandbox off virtual-kubelet nodes, privileged or not,
// gets EGRESS_ON_DEMAND=true on its main container unless the Workload sets it; a Sandbox
// on a virtual-kubelet node does not get it.
func TestSandboxEgressOnDemandEnv(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*v1.Workload)
		want   string
	}{
		"default":         {mutate: func(*v1.Workload) {}, want: "true"},
		"privileged":      {mutate: func(w *v1.Workload) { v1.SetAnnotation(w, v1.WorkloadPrivilegedAnnotation, v1.TrueStr) }, want: "true"},
		"workload sets":   {mutate: func(w *v1.Workload) { w.Spec.Env[sandboxEgressOnDemandEnvName] = "false" }, want: "false"},
		"virtual-kubelet": {mutate: externalSandbox},
	} {
		t.Run(name, func(t *testing.T) {
			obj, err := renderAgentSandbox(t, tc.mutate)
			assert.NilError(t, err)
			entry, found := envByName(mainContainer(t, obj)["env"].([]interface{}))[sandboxEgressOnDemandEnvName]
			if tc.want == "" {
				assert.Assert(t, !found, "a virtual-kubelet Sandbox has %s", sandboxEgressOnDemandEnvName)
				return
			}
			assert.Assert(t, found)
			assert.Equal(t, entry["value"], tc.want)
		})
	}
}

func TestSigningSecretMountsOnlyOnTheInitContainer(t *testing.T) {
	workload := &v1.Workload{}
	workload.Name = "sbx-1"
	workload.Spec.Resources = []v1.WorkloadResource{{}}
	workload.Spec.Secrets = []v1.SecretEntity{
		{Id: "sbx-1", Type: v1.SecretGeneral},
		{Id: "other", Type: v1.SecretGeneral},
	}
	container := map[string]interface{}{}
	modifyVolumeMounts(container, workload, nil, 0)
	mainPaths := mountPathCounts(container["volumeMounts"])
	assert.Equal(t, mainPaths[common.SecretPath+"/sbx-1"], 0)
	assert.Equal(t, mainPaths[common.SecretPath+"/other"], 1)

	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"initContainers": []interface{}{map[string]interface{}{"name": "envd-injector"}},
		},
	}}
	assert.NilError(t, modifyInitContainerVolumeMounts(obj, workload, nil, []string{"spec", "initContainers"}))
	inits := obj.Object["spec"].(map[string]interface{})["initContainers"].([]interface{})
	initPaths := mountPathCounts(inits[0].(map[string]interface{})["volumeMounts"])
	assert.Equal(t, initPaths[common.SecretPath+"/sbx-1"], 1)
	assert.Equal(t, initPaths[common.SecretPath+"/other"], 0)
}

func mountPathCounts(raw interface{}) map[string]int {
	counts := map[string]int{}
	mounts, _ := raw.([]interface{})
	for _, mount := range mounts {
		path, _ := mount.(map[string]interface{})["mountPath"].(string)
		counts[path]++
	}
	return counts
}

func TestCICDWorkloadWithParentAPIKey(t *testing.T) {
	parent := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "scale-set", Labels: map[string]string{v1.UserIdLabel: "user-1"}}}
	parent.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind
	v1.SetAnnotation(parent, v1.UserEncryptedAPIKeyAnnotation, "parent-api-key")

	runner := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "runner", Labels: map[string]string{v1.UserIdLabel: "user-1"}}}
	runner.Spec.GroupVersionKind.Kind = common.CICDEphemeralRunnerKind
	runner.Spec.Workspace = "ws"

	derived := cicdWorkloadWithParentAPIKey(runner, parent)
	assert.Equal(t, "parent-api-key", v1.GetAnnotation(derived, v1.UserEncryptedAPIKeyAnnotation))
	assert.Equal(t, "", v1.GetAnnotation(runner, v1.UserEncryptedAPIKeyAnnotation), "the runner workload itself is not changed")
	envs, err := buildEnvironment(derived, nil, -1)
	assert.NilError(t, err)
	assert.Equal(t, true, findEnv(envs, jobutils.UserApiKeyEnv, "parent-api-key"))

	_, err = buildEnvironment(runner, nil, -1)
	assert.Assert(t, err != nil, "an ephemeral runner without its scale set's key fails")

	bare := parent.DeepCopy()
	v1.RemoveAnnotation(bare, v1.UserEncryptedAPIKeyAnnotation)
	assert.Assert(t, cicdWorkloadWithParentAPIKey(runner, bare) == runner, "a scale set without a key leaves the runner unchanged")

	other := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "train"}}
	other.Spec.GroupVersionKind.Kind = common.PytorchJobKind
	assert.Assert(t, cicdWorkloadWithParentAPIKey(other, parent) == other)
	assert.Assert(t, cicdWorkloadWithParentAPIKey(runner, nil) == runner)

	foreign := runner.DeepCopy()
	foreign.Labels[v1.UserIdLabel] = "user-2"
	assert.Assert(t, cicdWorkloadWithParentAPIKey(foreign, parent) == foreign, "a runner of another user gets no key")
	_, err = buildEnvironment(cicdWorkloadWithParentAPIKey(foreign, parent), nil, -1)
	assert.Assert(t, err != nil)

	unowned := runner.DeepCopy()
	delete(unowned.Labels, v1.UserIdLabel)
	assert.Assert(t, cicdWorkloadWithParentAPIKey(unowned, parent) == unowned, "a runner without a user id gets no key")
}

// cicdScaleSetForTest is a CICD scale set workload carrying enc as its encrypted API key annotation.
func cicdScaleSetForTest(enc string) *v1.Workload {
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Labels[v1.UserIdLabel] = "user-cicd"
	workload.Spec.Env[common.GithubConfigUrl] = "https://github.com/test/repo"
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "test-github-secret")
	v1.SetAnnotation(workload, v1.AdminControlPlaneAnnotation, "10.0.0.1")
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, "runner")
	v1.RemoveAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation)
	if enc != "" {
		v1.SetAnnotation(workload, v1.UserEncryptedAPIKeyAnnotation, enc)
	}
	workload.Spec.GroupVersionKind.Kind = common.CICDScaleRunnerSetKind
	return workload
}

func TestCICDAPIKeyRefusesUnusableAnnotations(t *testing.T) {
	_, err := cicdAPIKey(cicdScaleSetForTest(""))
	assert.ErrorContains(t, err, "missing the encrypted API key annotation")

	_, err = cicdAPIKey(cicdScaleSetForTest("   "))
	assert.ErrorContains(t, err, "is empty")

	assert.Assert(t, safecrypto.NewCrypto() != nil)
	commonconfig.SetValue("crypto.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("crypto.enable", "false") })
	_, err = cicdAPIKey(cicdScaleSetForTest("not-a-ciphertext"))
	assert.ErrorContains(t, err, "failed to decrypt")
}

func TestModifyContainersFailsWithoutCICDAPIKey(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"containers": []interface{}{map[string]interface{}{"name": "runner"}}},
	}}
	err := modifyContainers(obj, cicdScaleSetForTest(""), jobutils.TestWorkspaceData.DeepCopy(), []string{"spec", "containers"}, 0)
	assert.ErrorContains(t, err, "encrypted API key")
}

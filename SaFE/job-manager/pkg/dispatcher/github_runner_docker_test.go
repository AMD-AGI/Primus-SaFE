/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"context"
	"strings"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// githubRunnerDockerTemplate is a hosted runner template with the Docker sidecar parts and unrelated entries.
const githubRunnerDockerTemplate = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: github-hosted-runner-template
  namespace: "primus-safe"
  labels:
    primus-safe.workload.version: v1
    primus-safe.workload.kind: GithubRunner
    primus-safe.workload.default: "true"
  annotations:
    primus-safe.main.container: runner
    primus-safe.cicd.docker-enabled: "DOCKER_DEFAULT"
data:
 template: |
  apiVersion: apps/v1
  kind: StatefulSet
  spec:
    template:
      spec:
        initContainers:
        - name: init-dind-externals
          image: ghcr.io/actions/actions-runner:2.328.0
        - name: extra-init
          image: busybox:latest
        - name: dind
          image: docker:dind
        containers:
        - name: runner
          image: ghcr.io/actions/actions-runner:latest
          env:
            - name: DOCKER_HOST
              value: unix:///var/run/docker.sock
            - name: RUNNER_WAIT_FOR_DOCKER_IN_SECONDS
              value: "120"
            - name: POD_NAME
              value: pod
          volumeMounts:
          - name: work
            mountPath: /home/runner/_work
          - name: dind-sock
            mountPath: /var/run
          - name: dind-externals
            mountPath: /home/runner/externals
        volumes:
        - name: work
          emptyDir: {}
        - name: dind-sock
          emptyDir: {}
        - name: dind-externals
          emptyDir: {}
        - name: extra-volume
          emptyDir: {}
`

// entryNames returns the name of every entry of the list at the given path.
func entryNames(t *testing.T, obj map[string]interface{}, path ...string) []string {
	entries, _, err := unstructured.NestedSlice(obj, path...)
	assert.NilError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.(map[string]interface{})["name"].(string))
	}
	return names
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func TestGithubRunnerDockerFollowsWorkload(t *testing.T) {
	tests := []struct {
		name           string
		templateDocker string
		authorized     bool
		wantDocker     bool
	}{
		{"cluster default on", "true", false, true},
		{"cluster default off", "false", false, false},
		{"authorized workload over default off", "false", true, true},
		{"authorized workload with default on", "true", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := jobutils.TestWorkspaceData.DeepCopy()
			workload := jobutils.TestWorkloadData.DeepCopy()
			workload.Spec.Kind = common.CICDGithubRunnerKind
			workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.CICDGithubRunnerKind}
			workload.Spec.Workspace = workspace.Name
			workload.Spec.Images = []string{"ghcr.io/actions/actions-runner:latest"}
			workload.Spec.Env[common.GithubConfigUrl] = "https://github.com/test/repo"
			v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "runner-secret")
			v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
			if tt.authorized {
				v1.SetAnnotation(workload, v1.WorkloadCICDDockerAnnotation, v1.TrueStr)
			}

			configmap, err := parseConfigmap(strings.ReplaceAll(githubRunnerDockerTemplate, "DOCKER_DEFAULT", tt.templateDocker))
			assert.NilError(t, err)
			metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
			scheme, err := genMockScheme()
			assert.NilError(t, err)
			adminClient := fake.NewClientBuilder().WithObjects(
				configmap, jobutils.TestGithubRunnerResourceTemplate, workspace).WithScheme(scheme).Build()

			r := DispatcherReconciler{Client: adminClient}
			obj, err := r.generateK8sObject(context.Background(), workload, nil)
			assert.NilError(t, err)

			podSpec := []string{"spec", "template", "spec"}
			inits := entryNames(t, obj.Object, append(podSpec, "initContainers")...)
			volumes := entryNames(t, obj.Object, append(podSpec, "volumes")...)
			containers, _, err := unstructured.NestedSlice(obj.Object, append(podSpec, "containers")...)
			assert.NilError(t, err)
			runner := containers[0].(map[string]interface{})
			envs := entryNames(t, runner, "env")
			mounts := entryNames(t, runner, "volumeMounts")

			assert.Assert(t, containsName(inits, "extra-init"))
			assert.Assert(t, containsName(volumes, "extra-volume"))
			assert.Equal(t, containsName(inits, "init-dind-externals"), tt.wantDocker)
			assert.Equal(t, containsName(inits, "dind"), tt.wantDocker)
			assert.Equal(t, containsName(volumes, "dind-sock"), tt.wantDocker)
			assert.Equal(t, containsName(volumes, "dind-externals"), tt.wantDocker)
			assert.Equal(t, containsName(envs, "DOCKER_HOST"), tt.wantDocker)
			assert.Equal(t, containsName(envs, "RUNNER_WAIT_FOR_DOCKER_IN_SECONDS"), tt.wantDocker)
			assert.Equal(t, containsName(mounts, "dind-sock"), tt.wantDocker)
			assert.Assert(t, containsName(envs, "POD_NAME"))
		})
	}
}

func TestRemoveGithubRunnerDockerDropsEmptyLists(t *testing.T) {
	template := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
			"initContainers": []interface{}{map[string]interface{}{"name": "dind"}},
			"volumes":        []interface{}{map[string]interface{}{"name": "work"}},
			"containers": []interface{}{map[string]interface{}{
				"name":         "runner",
				"env":          []interface{}{map[string]interface{}{"name": "DOCKER_HOST"}},
				"volumeMounts": []interface{}{map[string]interface{}{"name": "work"}},
			}},
		}}},
	}}
	assert.NilError(t, removeGithubRunnerDocker(template))

	podSpec, _, err := unstructured.NestedMap(template.Object, "spec", "template", "spec")
	assert.NilError(t, err)
	_, hasInits := podSpec["initContainers"]
	_, hasVolumes := podSpec["volumes"]
	assert.Assert(t, !hasInits)
	assert.Assert(t, !hasVolumes)
	runner := podSpec["containers"].([]interface{})[0].(map[string]interface{})
	_, hasEnv := runner["env"]
	_, hasMounts := runner["volumeMounts"]
	assert.Assert(t, !hasEnv)
	assert.Assert(t, !hasMounts)
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// dockerRunnerObject is the pod of the chart's EphemeralRunner template as far as Docker goes: the
// Docker daemon sidecar, the init container that fills the runner externals, and the runner that
// reaches the daemon through the shared /var/run.
func dockerRunnerObject() *unstructured.Unstructured {
	mount := func(name, path string) interface{} {
		return map[string]interface{}{"name": name, "mountPath": path}
	}
	env := func(name, value string) interface{} {
		return map[string]interface{}{"name": name, "value": value}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"spec": map[string]interface{}{
			"initContainers": []interface{}{
				map[string]interface{}{"name": "init-dind-externals",
					"volumeMounts": []interface{}{mount("dind-externals", "/home/runner/tmpDir")}},
				map[string]interface{}{"name": "dind", "restartPolicy": "Always",
					"securityContext": map[string]interface{}{"privileged": true},
					"volumeMounts": []interface{}{mount("work", "/home/runner/_work"),
						mount("dind-sock", "/var/run"), mount("dind-externals", "/home/runner/externals")}},
				map[string]interface{}{"name": "preprocess",
					"volumeMounts": []interface{}{mount("shared-data", "/shared-data")}},
			},
			"containers": []interface{}{map[string]interface{}{"name": "runner",
				"env": []interface{}{env("RUNNER_ALLOW_RUNASROOT", "1"),
					env("DOCKER_HOST", "unix:///var/run/docker.sock"), env("RUNNER_WAIT_FOR_DOCKER_IN_SECONDS", "120")},
				"volumeMounts": []interface{}{mount("work", "/home/runner/_work"), mount("dind-sock", "/var/run"),
					mount("dind-externals", "/home/runner/externals"), mount("shared-data", "/shared-data")}}},
			"volumes": []interface{}{
				map[string]interface{}{"name": "work", "emptyDir": map[string]interface{}{}},
				map[string]interface{}{"name": "dind-sock", "emptyDir": map[string]interface{}{}},
				map[string]interface{}{"name": "dind-externals", "emptyDir": map[string]interface{}{}},
				map[string]interface{}{"name": "shared-data", "emptyDir": map[string]interface{}{}},
			},
		}}}}
}

// dockerRunnerWorkload is an EphemeralRunner with the given Docker in Pod annotation; "" leaves
// the annotation out.
func dockerRunnerWorkload(dockerInPod string) *v1.Workload {
	w := &v1.Workload{}
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.CICDEphemeralRunnerKind, Version: "v1"}
	v1.SetAnnotation(w, v1.MainContainerAnnotation, "runner")
	if dockerInPod != "" {
		v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, dockerInPod)
	}
	return w
}

// podShape summarizes a rendered pod: the names of its init containers and volumes, and per
// container (init containers included) its mounts as "volume@path" and its env values.
type podShape struct {
	inits, volumes []string
	mounts         map[string][]string
	env            map[string]map[string]string
	raw            map[string]map[string]interface{}
	rawVolumes     map[string]map[string]interface{}
}

func shapeOf(t *testing.T, obj *unstructured.Unstructured, podPath ...string) podShape {
	t.Helper()
	s := podShape{mounts: map[string][]string{}, env: map[string]map[string]string{},
		raw: map[string]map[string]interface{}{}, rawVolumes: map[string]map[string]interface{}{}}
	for _, field := range []string{"initContainers", "containers"} {
		containers, _, err := jobutils.NestedSlice(obj.Object, append(append([]string{}, podPath...), field))
		assert.NilError(t, err)
		for _, entry := range containers {
			c := entry.(map[string]interface{})
			name := c["name"].(string)
			if field == "initContainers" {
				s.inits = append(s.inits, name)
			}
			s.raw[name] = c
			s.env[name] = map[string]string{}
			mounts, _ := c["volumeMounts"].([]interface{})
			for _, m := range mounts {
				mm := m.(map[string]interface{})
				s.mounts[name] = append(s.mounts[name], mm["name"].(string)+"@"+mm["mountPath"].(string))
			}
			envs, _ := c["env"].([]interface{})
			for _, e := range envs {
				ee := e.(map[string]interface{})
				s.env[name][ee["name"].(string)], _ = ee["value"].(string)
			}
		}
	}
	volumes, _, err := jobutils.NestedSlice(obj.Object, append(append([]string{}, podPath...), "volumes"))
	assert.NilError(t, err)
	for _, entry := range volumes {
		v := entry.(map[string]interface{})
		s.volumes = append(s.volumes, v["name"].(string))
		s.rawVolumes[v["name"].(string)] = v
	}
	return s
}

// The CI/CD templates of the chart name their Docker daemon, its externals init container and
// their volumes the way applyDockerInPod looks for them.
func TestChartDockerTemplatesUseTheDispatcherNames(t *testing.T) {
	_, here, _, ok := runtime.Caller(0)
	assert.Assert(t, ok)
	// here is .../SaFE/job-manager/pkg/dispatcher/docker_in_pod_test.go
	dir := filepath.Join(filepath.Dir(here), "..", "..", "..", "charts", "primus-safe", "templates", "configmap")
	for _, file := range []string{"github_runner_template.yaml", "github_hosted_runner_template.yaml",
		"unified_job_template.yaml"} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		assert.NilError(t, err)
		for _, want := range []string{
			"- name: " + dindContainer + "\n",
			"- name: " + dindExternalsContainer + "\n",
			"name: " + dindSockVolume + "\n",
			"name: " + dindExternalsVolume + "\n",
			"- name: " + dockerHostEnv + "\n",
			"- name: " + runnerWaitDockerEnv + "\n",
		} {
			assert.Assert(t, strings.Contains(string(raw), want), "%s lacks %q", file, want)
		}
	}
}

// dispatchChartHostedRunner renders a GithubRunner workload through generateK8sObject with the
// chart's own hosted runner template.
func dispatchChartHostedRunner(t *testing.T, mutate func(*v1.Workload)) podShape {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is not installed")
	}
	var stderr bytes.Buffer
	cmd := exec.Command("helm", "template", primusSafeChart, "--namespace", common.PrimusSafeNamespace,
		"--show-only", "templates/configmap/github_hosted_runner_template.yaml")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	assert.NilError(t, err, stderr.String())
	configmap, err := parseConfigmap(string(out))
	assert.NilError(t, err)

	workspace := jobutils.TestWorkspaceData.DeepCopy()
	workload := jobutils.TestWorkloadData.DeepCopy()
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: common.CICDGithubRunnerKind}
	workload.Spec.Workspace = workspace.Name
	workload.Spec.Secrets = []v1.SecretEntity{{Id: "runner-secret", Type: v1.SecretGeneral}}
	workload.Spec.Env[common.GithubConfigUrl] = "https://github.com/test/repo"
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "runner-secret")
	v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, v1.TrueStr)
	v1.SetAnnotation(workload, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
	v1.SetLabel(workload, v1.UserIdLabel, "user-1")
	mutate(workload)
	scheme, err := genMockScheme()
	assert.NilError(t, err)
	r := DispatcherReconciler{Client: fake.NewClientBuilder().WithObjects(
		configmap, jobutils.TestGithubRunnerResourceTemplate, workspace).WithScheme(scheme).Build()}
	obj, err := r.generateK8sObject(context.Background(), workload, nil)
	assert.NilError(t, err)
	return shapeOf(t, obj, "spec", "template", "spec")
}

// The chart's hosted runner template, dispatched: no Docker without Docker in Pod, the template's
// daemon with it on a kubelet node, and the node's socket on external capacity.
func TestChartHostedRunnerDockerInPod(t *testing.T) {
	off := dispatchChartHostedRunner(t, func(w *v1.Workload) {})
	_, hasDind := off.raw["dind"]
	_, hasExternals := off.raw["init-dind-externals"]
	assert.Assert(t, !hasDind && !hasExternals)
	_, hasHost := off.env["runner"]["DOCKER_HOST"]
	assert.Assert(t, !hasHost)
	for _, name := range off.volumes {
		assert.Assert(t, name != "dind-sock" && name != "dind-externals" && name != "docker-sock", name)
	}

	on := dispatchChartHostedRunner(t, dockerOn)
	assert.Equal(t, on.raw["dind"]["securityContext"].(map[string]interface{})["privileged"], true)
	assert.Equal(t, on.env["runner"]["DOCKER_HOST"], "unix:///var/run/docker.sock")
	hasSock := false
	for _, m := range on.mounts["runner"] {
		hasSock = hasSock || m == "dind-sock@/var/run"
	}
	assert.Assert(t, hasSock)

	external := dispatchChartHostedRunner(t, func(w *v1.Workload) {
		dockerOn(w)
		kubeSchedulerPlacement(w)
	})
	_, hasDind = external.raw["dind"]
	assert.Assert(t, !hasDind)
	assert.DeepEqual(t, external.rawVolumes["docker-sock"]["hostPath"],
		map[string]interface{}{"path": "/var/run/docker.sock", "type": "Socket"})
	assert.Equal(t, external.env["runner"]["DOCKER_HOST"], "unix:///var/run/docker.sock")
	for name, c := range external.raw {
		sc, _ := c["securityContext"].(map[string]interface{})
		assert.Assert(t, sc["privileged"] != true, "container %s", name)
	}
}

// With Docker in Pod off, a CI/CD pod loses the Docker daemon and everything that exists for it.
func TestDockerInPodOffStripsTemplateDocker(t *testing.T) {
	obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload("false"), ephemeralRunnerSpec()
	assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
	s := shapeOf(t, obj, "spec", "spec")
	assert.DeepEqual(t, s.inits, []string{"preprocess"})
	assert.DeepEqual(t, s.volumes, []string{"work", "shared-data"})
	assert.DeepEqual(t, s.mounts["runner"], []string{"work@/home/runner/_work", "shared-data@/shared-data"})
	assert.DeepEqual(t, s.env["runner"], map[string]string{"RUNNER_ALLOW_RUNASROOT": "1"})
}

// With Docker in Pod on, and for a workload created before the annotation existed, a CI/CD pod on
// a kubelet node keeps the template's Docker daemon as it is.
func TestDockerInPodOnKeepsTemplateDocker(t *testing.T) {
	for _, value := range []string{v1.TrueStr, ""} {
		obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload(value), ephemeralRunnerSpec()
		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		assert.DeepEqual(t, obj.Object, dockerRunnerObject().Object)
	}
}

// On external capacity a CI/CD pod has no daemon of its own: the runner mounts the node's per-pod
// Docker socket, and keeps the work and externals volumes the job containers bind.
func TestDockerInPodOnExternalCICDUsesNodeSocket(t *testing.T) {
	for _, value := range []string{v1.TrueStr, ""} {
		obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload(value), ephemeralRunnerSpec()
		kubeSchedulerPlacement(w)
		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		s := shapeOf(t, obj, "spec", "spec")
		assert.DeepEqual(t, s.inits, []string{"init-dind-externals", "preprocess"})
		assert.DeepEqual(t, s.volumes, []string{"work", "dind-externals", "shared-data", "docker-sock"})
		assert.DeepEqual(t, s.rawVolumes["docker-sock"]["hostPath"],
			map[string]interface{}{"path": "/var/run/docker.sock", "type": "Socket"})
		assert.DeepEqual(t, s.mounts["runner"], []string{"work@/home/runner/_work",
			"dind-externals@/home/runner/externals", "shared-data@/shared-data", "docker-sock@/var/run/docker.sock"})
		assert.DeepEqual(t, s.mounts["init-dind-externals"], []string{"dind-externals@/home/runner/tmpDir"})
		assert.Equal(t, s.env["runner"]["DOCKER_HOST"], "unix:///var/run/docker.sock")
		assert.Equal(t, s.env["runner"]["RUNNER_WAIT_FOR_DOCKER_IN_SECONDS"], "120")
	}
}

// A CI/CD kind gets Docker only from its template: a template without the daemon is left as it
// is, on a kubelet node and on external capacity, whatever the workload asks for.
func TestDockerInPodLeavesCICDTemplatesWithoutDaemon(t *testing.T) {
	bare := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{"name": "runner"}},
			}}}}
	}
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.CICDGithubRunnerKind, common.UnifiedJobKind} {
		for _, value := range []string{v1.TrueStr, "", "false"} {
			for _, external := range []bool{false, true} {
				obj, w, spec := bare(), dockerRunnerWorkload(value), ephemeralRunnerSpec()
				w.Spec.Kind = kind
				if external {
					kubeSchedulerPlacement(w)
				}
				assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
				assert.DeepEqual(t, obj.Object, bare().Object)
			}
		}
	}
}

// The scale set's own pod only talks to GitHub and the apiserver; the setting is for its jobs.
func TestDockerInPodLeavesTheScaleSetPod(t *testing.T) {
	for _, external := range []bool{false, true} {
		obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload(v1.TrueStr), ephemeralRunnerSpec()
		w.Spec.Kind = common.CICDScaleRunnerSetKind
		if external {
			kubeSchedulerPlacement(w)
		}
		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		assert.DeepEqual(t, obj.Object, dockerRunnerObject().Object)
	}
}

// clusterOfVersion is a data plane cluster whose apiserver reports gitVersion.
func clusterOfVersion(gitVersion string) *syncer.ClusterClientSets {
	clientSet := k8sfake.NewSimpleClientset()
	clientSet.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: gitVersion}
	sets := &syncer.ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "test", clientSet))
	return sets
}

func dockerOn(w *v1.Workload) {
	v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, v1.TrueStr)
}

func dockerOnAuthorized(w *v1.Workload) {
	dockerOn(w)
	v1.SetAnnotation(w, v1.WorkloadDockerInPodAuthzAnnotation, v1.TrueStr)
}

// podNetwork drops the RDMA request of the fixture workload, which puts its pods on the host network.
func podNetwork(w *v1.Workload) {
	for i := range w.Spec.Resources {
		w.Spec.Resources[i].RdmaResource = ""
	}
}

// On external capacity a workload of any kind mounts the node's per-pod Docker socket into its
// main container. No container is added and no authorization mark is needed.
func TestDockerInPodOnExternalMountsNodeSocket(t *testing.T) {
	for _, kind := range []string{common.PytorchJobKind, common.DeploymentKind, common.JobKind, common.SandboxKind} {
		t.Run(kind, func(t *testing.T) {
			obj, workload, spec, err := renderWorkloadErr(t, kind, jobutils.TestWorkspaceData.DeepCopy(), nil,
				func(w *v1.Workload) {
					dockerOn(w)
					kubeSchedulerPlacement(w)
				})
			assert.NilError(t, err)
			main := v1.GetMainContainer(workload)
			s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
			assert.DeepEqual(t, s.rawVolumes["docker-sock"]["hostPath"],
				map[string]interface{}{"path": "/var/run/docker.sock", "type": "Socket"})
			for name, mounts := range s.mounts {
				has := false
				for _, m := range mounts {
					has = has || m == "docker-sock@/var/run/docker.sock"
				}
				assert.Equal(t, has, name == main, "container %s", name)
			}
			assert.Equal(t, s.env[main]["DOCKER_HOST"], "unix:///var/run/docker.sock")
			for _, init := range s.inits {
				assert.Assert(t, init != "dind")
			}
		})
	}
}

// On a kubelet node the pod runs a privileged Docker daemon as a native sidecar. The daemon sees
// the main container's volumes, so a bind mount of a path under them resolves, and the main
// container reaches it through DOCKER_HOST.
func TestDockerInPodOnNativeAddsDaemonSidecar(t *testing.T) {
	commonconfig.SetValue("workload.dind_image", "example/docker:dind")
	defer commonconfig.SetValue("workload.dind_image", "")
	for _, kind := range []string{common.PytorchJobKind, common.DeploymentKind, common.JobKind} {
		t.Run(kind, func(t *testing.T) {
			obj, workload, spec, err := renderWorkloadErr(t, kind, sandboxRootWorkspace(), nil,
				func(w *v1.Workload) {
					dockerOnAuthorized(w)
					podNetwork(w)
				})
			assert.NilError(t, err)
			main := v1.GetMainContainer(workload)
			s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
			assert.Equal(t, s.inits[len(s.inits)-1], "dind")
			dind := s.raw["dind"]
			assert.Equal(t, dind["image"], "example/docker:dind")
			assert.Equal(t, dind["restartPolicy"], "Always")
			assert.DeepEqual(t, dind["securityContext"],
				map[string]interface{}{"privileged": true, "runAsUser": int64(0), "runAsGroup": int64(0)})
			assert.DeepEqual(t, dind["args"],
				[]interface{}{"dockerd", "--host=unix:///var/run/dind/docker.sock", "--group=123"})
			assert.Assert(t, dind["startupProbe"] != nil)
			// The socket belongs to a group every container of the pod is in, so a main
			// container that does not run as root reaches the daemon.
			groups, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, &spec, "securityContext", "supplementalGroups"))
			assert.NilError(t, err)
			assert.Assert(t, containsSupplementalGroup(groups, 123), "%v", groups)
			// The daemon is limited to what the main container is limited to and requests nothing.
			limits := s.raw[main]["resources"].(map[string]interface{})["limits"].(map[string]interface{})
			assert.DeepEqual(t, dind["resources"], map[string]interface{}{
				"limits": map[string]interface{}{"cpu": limits["cpu"], "memory": limits["memory"],
					"ephemeral-storage": limits["ephemeral-storage"]},
				"requests": map[string]interface{}{"cpu": "0", "memory": "0", "ephemeral-storage": "0"},
			})
			assert.Assert(t, limits["cpu"] != nil && limits["memory"] != nil && limits["ephemeral-storage"] != nil)
			assert.DeepEqual(t, s.rawVolumes["dind-sock"]["emptyDir"], map[string]interface{}{})
			assert.Equal(t, s.env[main]["DOCKER_HOST"], "unix:///var/run/dind/docker.sock")

			// Every mount of the main container is also in the daemon, at the same path.
			assert.Assert(t, len(s.mounts[main]) > 1)
			daemon := map[string]bool{}
			for _, m := range s.mounts["dind"] {
				daemon[m] = true
			}
			for _, m := range s.mounts[main] {
				assert.Assert(t, daemon[m], "the daemon lacks %s", m)
			}
			assert.Assert(t, daemon["dind-sock@/var/run/dind"])
			_, hasSocket := s.rawVolumes["docker-sock"]
			assert.Assert(t, !hasSocket)
		})
	}
}

// A workload with several pod templates gets the Docker endpoint in each: the daemon sidecar on a
// kubelet node, the node socket on external capacity.
func TestDockerInPodReachesEveryPodTemplate(t *testing.T) {
	render := func(mutate func(*v1.Workload)) (*unstructured.Unstructured, *v1.Workload) {
		workspace := jobutils.TestWorkspaceData.DeepCopy()
		workload := jobutils.TestRayWorkloadData.DeepCopy()
		workload.Spec.Workspace = workspace.Name
		workload.Spec.Resources = append(workload.Spec.Resources, workload.Spec.Resources[1])
		workload.Spec.Images = append(workload.Spec.Images, "test-image2")
		workload.Spec.EntryPoints = append(workload.Spec.EntryPoints, "sh -c test2.sh")
		mutate(workload)
		configmap, err := parseConfigmap(TestRayJobTemplateConfig)
		assert.NilError(t, err)
		metav1.SetMetaDataAnnotation(&workload.ObjectMeta, v1.MainContainerAnnotation, v1.GetMainContainer(configmap))
		scheme, err := genMockScheme()
		assert.NilError(t, err)
		adminClient := fake.NewClientBuilder().
			WithObjects(configmap, jobutils.TestRayJobResourceTemplate, workspace).WithScheme(scheme).Build()
		r := DispatcherReconciler{Client: adminClient}
		obj, err := r.generateK8sObject(context.Background(), workload, clusterOfVersion("v1.35.4"))
		assert.NilError(t, err)
		return obj, workload
	}
	specs := jobutils.TestRayJobResourceTemplate.Spec.ResourceSpecs[:3]

	obj, workload := render(dockerOnAuthorized)
	for i := range specs {
		s := shapeOf(t, obj, podSpecPath(workload, &specs[i])...)
		assert.Equal(t, s.inits[len(s.inits)-1], "dind", "pod template %d", i)
		assert.Equal(t, len(s.rawVolumes["dind-sock"]), 2, "pod template %d", i)
		hasEndpoint := false
		for name, env := range s.env {
			if name != "dind" && env["DOCKER_HOST"] == "unix:///var/run/dind/docker.sock" {
				hasEndpoint = true
			}
		}
		assert.Assert(t, hasEndpoint, "pod template %d", i)
	}

	obj, workload = render(func(w *v1.Workload) {
		dockerOn(w)
		kubeSchedulerPlacement(w)
	})
	for i := range specs {
		s := shapeOf(t, obj, podSpecPath(workload, &specs[i])...)
		assert.DeepEqual(t, s.rawVolumes["docker-sock"]["hostPath"],
			map[string]interface{}{"path": "/var/run/docker.sock", "type": "Socket"})
		for _, init := range s.inits {
			assert.Assert(t, init != "dind", "pod template %d", i)
		}
	}
}

// A kind whose pod spec sits under a service role (extraPodSpec) gets the Docker endpoint there.
func TestDockerInPodOnServiceRolePodSpec(t *testing.T) {
	spec := v1.ResourceSpec{
		PrePaths:      []string{"spec", "services", "role0"},
		PodSpecPaths:  []string{"extraPodSpec"},
		TemplatePaths: []string{"extraPodSpec"},
	}
	for _, kind := range []string{common.InferaDeploymentKind, common.DynamoDeploymentKind} {
		for _, external := range []bool{true, false} {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"spec": map[string]interface{}{"services": map[string]interface{}{
					"role0": map[string]interface{}{"extraPodSpec": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{"name": "main"}},
					}},
				}},
			}}
			workload := &v1.Workload{
				ObjectMeta: metav1.ObjectMeta{Name: "serving", Annotations: map[string]string{
					v1.MainContainerAnnotation: "main",
				}},
				Spec: v1.WorkloadSpec{
					GroupVersionKind: v1.GroupVersionKind{Kind: kind, Version: "v1"},
					Resources:        []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi"}},
				},
			}
			dockerOnAuthorized(workload)
			if external {
				kubeSchedulerPlacement(workload)
			}
			assert.NilError(t, applyDockerInPod(obj, workload, &spec, 0))
			s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
			if external {
				assert.Equal(t, s.env["main"]["DOCKER_HOST"], "unix:///var/run/docker.sock", kind)
				assert.DeepEqual(t, s.mounts["main"], []string{"docker-sock@/var/run/docker.sock"})
				assert.Equal(t, len(s.inits), 0, kind)
			} else {
				assert.Equal(t, s.env["main"]["DOCKER_HOST"], "unix:///var/run/dind/docker.sock", kind)
				assert.DeepEqual(t, s.mounts["main"], []string{"dind-sock@/var/run/dind"})
				assert.DeepEqual(t, s.inits, []string{"dind"})
			}
		}
	}
}

// In a pod on the host network the daemon runs with the arguments it has in any other pod.
func TestDockerInPodDaemonOnHostNetwork(t *testing.T) {
	obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, sandboxRootWorkspace(), nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
			v1.SetAnnotation(w, v1.ForceHostNetworkAnnotation, v1.TrueStr)
		})
	assert.NilError(t, err)
	hostNetwork, _, err := unstructured.NestedBool(obj.Object, podSpecPath(workload, &spec, "hostNetwork")...)
	assert.NilError(t, err)
	assert.Assert(t, hostNetwork)
	s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
	assert.DeepEqual(t, s.raw["dind"]["args"],
		[]interface{}{"dockerd", "--host=unix:///var/run/dind/docker.sock", "--group=123"})
}

// When the workload's resources change, the daemon's limits follow the main container's.
func TestDockerInPodDaemonLimitsFollowTheMainContainer(t *testing.T) {
	workspace := sandboxRootWorkspace()
	obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, workspace, nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
		})
	assert.NilError(t, err)
	workload.Spec.Resources[0].CPU = "3"
	workload.Spec.Resources[0].Memory = "7Gi"
	r := DispatcherReconciler{}
	assert.NilError(t, r.applyWorkloadSpecToObject(context.Background(), nil, obj, workload, workspace,
		renderCases[common.PytorchJobKind].rt, nil))
	s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
	limits := s.raw[v1.GetMainContainer(workload)]["resources"].(map[string]interface{})["limits"].(map[string]interface{})
	assert.Equal(t, limits["cpu"], "3")
	daemon := s.raw["dind"]["resources"].(map[string]interface{})
	assert.DeepEqual(t, daemon["limits"], map[string]interface{}{"cpu": "3", "memory": "7Gi",
		"ephemeral-storage": limits["ephemeral-storage"]})
	assert.DeepEqual(t, daemon["requests"], map[string]interface{}{"cpu": "0", "memory": "0", "ephemeral-storage": "0"})
}

// dockerPlainPod is the pod of a workload without a templated daemon: one main container that
// mounts volume at mountPath.
func dockerPlainPod(volume map[string]interface{}, mountPath string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"spec": map[string]interface{}{
			"containers": []interface{}{map[string]interface{}{"name": "main",
				"volumeMounts": []interface{}{map[string]interface{}{"name": volume["name"], "mountPath": mountPath}}}},
			"volumes": []interface{}{volume},
		}}}}
}

// dockerPlainWorkload is a PyTorchJob with Docker in Pod on and authorized.
func dockerPlainWorkload() *v1.Workload {
	w := &v1.Workload{}
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.PytorchJobKind, Version: "v1"}
	v1.SetAnnotation(w, v1.MainContainerAnnotation, "main")
	dockerOnAuthorized(w)
	return w
}

// A main container that already mounts another volume where the Docker endpoint goes is refused,
// instead of being left without the endpoint.
func TestDockerInPodRefusesAnOccupiedEndpointPath(t *testing.T) {
	data := func() map[string]interface{} {
		return map[string]interface{}{"name": "data", "emptyDir": map[string]interface{}{}}
	}
	spec := ephemeralRunnerSpec()

	err := applyDockerInPod(dockerPlainPod(data(), "/var/run/dind"), dockerPlainWorkload(), &spec, 0)
	assert.ErrorContains(t, err, "/var/run/dind")

	external := dockerPlainWorkload()
	kubeSchedulerPlacement(external)
	err = applyDockerInPod(dockerPlainPod(data(), "/var/run/docker.sock"), external, &spec, 0)
	assert.ErrorContains(t, err, "/var/run/docker.sock")
}

// A workload whose Secret has the name of the Docker endpoint volume is refused: the Secret's
// volume is not taken for the endpoint.
func TestDockerInPodRefusesASecretOfTheEndpointVolumeName(t *testing.T) {
	secret := func(name string) map[string]interface{} {
		return map[string]interface{}{"name": name, "secret": map[string]interface{}{"secretName": name}}
	}
	spec := ephemeralRunnerSpec()

	err := applyDockerInPod(dockerPlainPod(secret("dind-sock"), common.SecretPath+"/dind-sock"),
		dockerPlainWorkload(), &spec, 0)
	assert.ErrorContains(t, err, "volume named dind-sock")

	external := dockerPlainWorkload()
	kubeSchedulerPlacement(external)
	err = applyDockerInPod(dockerPlainPod(secret("docker-sock"), common.SecretPath+"/docker-sock"), external, &spec, 0)
	assert.ErrorContains(t, err, "volume named docker-sock")
}

// A Secret of the workload that has the name of a template's Docker volume stays with its mount
// when the template's daemon is removed.
func TestDockerInPodKeepsASecretOfADockerVolumeName(t *testing.T) {
	for _, tc := range []struct {
		value    string
		external bool
		volumes  []string
	}{
		{value: "false", volumes: []string{"work", "shared-data", "dind-sock"}},
		{value: v1.TrueStr, external: true, volumes: []string{"work", "dind-externals", "shared-data", "dind-sock", "docker-sock"}},
	} {
		obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload(tc.value), ephemeralRunnerSpec()
		if tc.external {
			kubeSchedulerPlacement(w)
		}
		volumes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "spec", "volumes")
		assert.NilError(t, unstructured.SetNestedSlice(obj.Object, append(volumes, map[string]interface{}{
			"name": "dind-sock", "secret": map[string]interface{}{"secretName": "dind-sock"}}), "spec", "spec", "volumes"))
		containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "spec", "containers")
		runner := containers[0].(map[string]interface{})
		runner["volumeMounts"] = append(runner["volumeMounts"].([]interface{}),
			map[string]interface{}{"name": "dind-sock", "mountPath": common.SecretPath + "/dind-sock"})
		assert.NilError(t, unstructured.SetNestedSlice(obj.Object, containers, "spec", "spec", "containers"))

		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		s := shapeOf(t, obj, "spec", "spec")
		assert.DeepEqual(t, s.volumes, tc.volumes)
		assert.DeepEqual(t, s.rawVolumes["dind-sock"]["secret"], map[string]interface{}{"secretName": "dind-sock"})
		kept, templated := false, false
		for _, mount := range s.mounts["runner"] {
			kept = kept || mount == "dind-sock@"+common.SecretPath+"/dind-sock"
			templated = templated || mount == "dind-sock@/var/run"
		}
		assert.Assert(t, kept && !templated, "mounts %v", s.mounts["runner"])
	}
}

// The daemon sidecar takes the proxy env of the main container, on create and on update, so it
// pulls images through the proxy the workload sets.
func TestDockerInPodDaemonTakesTheProxyOfTheMainContainer(t *testing.T) {
	commonconfig.SetValue("workload.dind_image", "example/docker:dind")
	defer commonconfig.SetValue("workload.dind_image", "")
	workspace := sandboxRootWorkspace()
	obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, workspace, nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
			w.Spec.Env["HTTP_PROXY"] = "http://proxy.example:3128"
			w.Spec.Env["HTTPS_PROXY"] = "http://proxy.example:3128"
			w.Spec.Env["NO_PROXY"] = ".svc,.cluster.local"
		})
	assert.NilError(t, err)
	assert.DeepEqual(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).env["dind"], map[string]string{
		"HTTP_PROXY": "http://proxy.example:3128", "HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": ".svc,.cluster.local"})

	workload.Spec.Env["HTTP_PROXY"] = "http://proxy.example:8080"
	workload.Spec.Env["no_proxy"] = "localhost"
	delete(workload.Spec.Env, "HTTPS_PROXY")
	v1.SetAnnotation(workload, v1.EnvToBeRemovedAnnotation, `["HTTPS_PROXY"]`)
	r := DispatcherReconciler{}
	assert.NilError(t, r.applyWorkloadSpecToObject(context.Background(), nil, obj, workload, workspace,
		renderCases[common.PytorchJobKind].rt, nil))
	assert.DeepEqual(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).env["dind"], map[string]string{
		"HTTP_PROXY": "http://proxy.example:8080", "NO_PROXY": ".svc,.cluster.local", "no_proxy": "localhost"})

	// A workload without a proxy gives the daemon no env.
	obj, workload, spec, err = renderWorkloadErr(t, common.PytorchJobKind, workspace, nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
		})
	assert.NilError(t, err)
	_, hasEnv := shapeOf(t, obj, podSpecPath(workload, &spec)...).raw["dind"]["env"]
	assert.Assert(t, !hasEnv)
}

// The daemon sidecar takes the proxy env the main container gets from a Secret exposed as env, by
// reference and in the order the container reads its sources. A name the main container sets in
// env is taken from there.
func TestDockerInPodDaemonTakesTheProxyOfASecretAsEnv(t *testing.T) {
	commonconfig.SetValue("workload.dind_image", "example/docker:dind")
	defer commonconfig.SetValue("workload.dind_image", "")
	workspace := sandboxRootWorkspace()
	obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, workspace, nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
			w.Spec.Env["NO_PROXY"] = ".svc"
			w.Spec.Secrets = []v1.SecretEntity{
				{Id: "proxy-a", Type: v1.SecretGeneral, AsEnv: true},
				{Id: "files", Type: v1.SecretGeneral},
				{Id: "proxy-b", Type: v1.SecretGeneral, AsEnv: true},
			}
		})
	assert.NilError(t, err)
	var want []interface{}
	for _, secret := range []string{"proxy-a", "proxy-b"} {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			want = append(want, map[string]interface{}{"name": name, "valueFrom": map[string]interface{}{
				"secretKeyRef": map[string]interface{}{"name": secret, "key": name, "optional": true}}})
		}
	}
	want = append(want, map[string]interface{}{"name": "NO_PROXY", "value": ".svc"})
	assert.DeepEqual(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).raw["dind"]["env"], want)

	// An update that takes the Secrets away takes their references away.
	workload.Spec.Secrets = nil
	containers, path, err := getContainers(workload, obj, spec)
	assert.NilError(t, err)
	for i := range containers {
		delete(containers[i].(map[string]interface{}), "envFrom")
	}
	assert.NilError(t, jobutils.SetNestedField(obj.Object, containers, path))
	assert.NilError(t, alignDockerDaemonProxy(obj, workload, &spec, 0))
	assert.DeepEqual(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).raw["dind"]["env"],
		[]interface{}{map[string]interface{}{"name": "NO_PROXY", "value": ".svc"}})
}

// A pod that carries the daemon sidecar is refused on a cluster older than the Kubernetes version
// that runs an init container as a sidecar. A pod without that sidecar is dispatched to any.
func TestDockerInPodDaemonSidecarNeedsItsKubernetesVersion(t *testing.T) {
	commonconfig.SetValue("workload.dind_image", "example/docker:dind")
	defer commonconfig.SetValue("workload.dind_image", "")
	spec := ephemeralRunnerSpec()
	data := map[string]interface{}{"name": "data", "emptyDir": map[string]interface{}{}}

	native, withDaemon := dockerPlainWorkload(), dockerPlainPod(data, "/data")
	assert.NilError(t, applyDockerInPod(withDaemon, native, &spec, 0))
	for gitVersion, refused := range map[string]bool{
		"v1.27.9": true, "v1.28.15": true, "v1.28.3-eks-1": true,
		"v1.29.0": false, "v1.29.4+k3s1": false, "v1.35.4": false,
	} {
		err := checkDockerDaemonSidecar(clusterOfVersion(gitVersion), withDaemon, native, &spec, 0)
		if !refused {
			assert.NilError(t, err, gitVersion)
			continue
		}
		assert.ErrorContains(t, err, "Kubernetes 1.29", gitVersion)
		assert.Assert(t, jobutils.IsUnrecoverableError(err), gitVersion)
	}
	// A version that cannot be read is an error the dispatch is retried on.
	err := checkDockerDaemonSidecar(clusterOfVersion(""), withDaemon, native, &spec, 0)
	assert.Assert(t, err != nil && !jobutils.IsUnrecoverableError(err), "%v", err)
	err = checkDockerDaemonSidecar(nil, withDaemon, native, &spec, 0)
	assert.Assert(t, err != nil && !jobutils.IsUnrecoverableError(err), "%v", err)

	external, nodeSocket := dockerPlainWorkload(), dockerPlainPod(data, "/data")
	kubeSchedulerPlacement(external)
	assert.NilError(t, applyDockerInPod(nodeSocket, external, &spec, 0))
	assert.NilError(t, checkDockerDaemonSidecar(clusterOfVersion("v1.27.9"), nodeSocket, external, &spec, 0))

	off, plain := dockerPlainWorkload(), dockerPlainPod(data, "/data")
	v1.RemoveAnnotation(off, v1.WorkloadDockerInPodAnnotation)
	assert.NilError(t, applyDockerInPod(plain, off, &spec, 0))
	assert.NilError(t, checkDockerDaemonSidecar(clusterOfVersion("v1.27.9"), plain, off, &spec, 0))

	// The dispatch of a workload asks the cluster it goes to.
	renderKubeVersion = "v1.28.15"
	defer func() { renderKubeVersion = "v1.35.4" }()
	_, _, _, err = renderWorkloadErr(t, common.PytorchJobKind, sandboxRootWorkspace(), nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
		})
	assert.ErrorContains(t, err, "Kubernetes 1.29")
	assert.Assert(t, jobutils.IsUnrecoverableError(err))
	_, _, _, err = renderWorkloadErr(t, common.PytorchJobKind, sandboxRootWorkspace(), nil, podNetwork)
	assert.NilError(t, err)
}

// A main container that already mounts the node's Docker socket at its path keeps that mount.
func TestDockerInPodKeepsAMountedNodeSocket(t *testing.T) {
	spec := ephemeralRunnerSpec()
	external := dockerPlainWorkload()
	kubeSchedulerPlacement(external)
	obj := dockerPlainPod(map[string]interface{}{"name": "host-docker",
		"hostPath": map[string]interface{}{"path": "/var/run/docker.sock"}}, "/var/run/docker.sock")
	assert.NilError(t, applyDockerInPod(obj, external, &spec, 0))
	s := shapeOf(t, obj, "spec", "spec")
	assert.DeepEqual(t, s.volumes, []string{"host-docker"})
	assert.DeepEqual(t, s.mounts["main"], []string{"host-docker@/var/run/docker.sock"})
}

// With Docker in Pod off, a DOCKER_HOST the workload sets in its env stays: only the template's
// own Docker env is removed.
func TestDockerInPodOffKeepsTheWorkloadsDockerHost(t *testing.T) {
	obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload("false"), ephemeralRunnerSpec()
	w.Spec.Env = map[string]string{"DOCKER_HOST": "tcp://docker.example:2375"}
	// updateContainers has written the workload env onto the container before applyDockerInPod runs.
	containers, _, err := jobutils.NestedSlice(obj.Object, []string{"spec", "spec", "containers"})
	assert.NilError(t, err)
	setEnvValue(containers[0].(map[string]interface{}), "DOCKER_HOST", "tcp://docker.example:2375")
	assert.NilError(t, jobutils.SetNestedField(obj.Object, containers, []string{"spec", "spec", "containers"}))

	assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
	s := shapeOf(t, obj, "spec", "spec")
	assert.DeepEqual(t, s.inits, []string{"preprocess"})
	assert.DeepEqual(t, s.env["runner"],
		map[string]string{"RUNNER_ALLOW_RUNASROOT": "1", "DOCKER_HOST": "tcp://docker.example:2375"})
}

// Without the mark the apiserver sets for workload/privileged, a kubelet node gets no daemon.
func TestDockerInPodOnNativeNeedsTheAuthorizationMark(t *testing.T) {
	_, _, _, err := renderWorkloadErr(t, common.PytorchJobKind, jobutils.TestWorkspaceData.DeepCopy(), nil, dockerOn)
	assert.ErrorContains(t, err, "Docker in Pod")
}

// A workload without Docker in Pod renders no Docker endpoint.
func TestDockerInPodOffRendersNoDocker(t *testing.T) {
	for _, external := range []bool{false, true} {
		obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, jobutils.TestWorkspaceData.DeepCopy(), nil,
			func(w *v1.Workload) {
				v1.SetAnnotation(w, v1.WorkloadDockerInPodAnnotation, "false")
				if external {
					kubeSchedulerPlacement(w)
				}
			})
		assert.NilError(t, err)
		s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
		for _, name := range append(append([]string{}, s.inits...), s.volumes...) {
			assert.Assert(t, name != "dind" && name != "dind-sock" && name != "docker-sock", name)
		}
		_, has := s.env[v1.GetMainContainer(workload)]["DOCKER_HOST"]
		assert.Assert(t, !has)
	}
}

// A pod of another kind than CI/CD that carries a container named as the daemon keeps it only with
// the mark: without it the workload is refused, as one without that container is.
func TestDockerInPodDaemonOfAnotherKindNeedsTheAuthorizationMark(t *testing.T) {
	pod := func() *unstructured.Unstructured {
		obj := dockerPlainPod(map[string]interface{}{"name": "data", "emptyDir": map[string]interface{}{}}, "/data")
		assert.NilError(t, jobutils.SetNestedField(obj.Object, []interface{}{map[string]interface{}{
			"name": "dind", "securityContext": map[string]interface{}{"privileged": true},
		}}, []string{"spec", "spec", "initContainers"}))
		return obj
	}
	spec := ephemeralRunnerSpec()

	unmarked := dockerPlainWorkload()
	v1.RemoveAnnotation(unmarked, v1.WorkloadDockerInPodAuthzAnnotation)
	assert.ErrorContains(t, applyDockerInPod(pod(), unmarked, &spec, 0), "not authorized")

	obj := pod()
	assert.NilError(t, applyDockerInPod(obj, dockerPlainWorkload(), &spec, 0))
	assert.DeepEqual(t, obj.Object, pod().Object)
}

// When an update takes away the DOCKER_HOST the workload set itself, the main container points at
// the daemon sidecar again.
func TestDockerInPodRestoresDockerHostOnUpdate(t *testing.T) {
	workspace := sandboxRootWorkspace()
	obj, workload, spec, err := renderWorkloadErr(t, common.PytorchJobKind, workspace, nil,
		func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
			w.Spec.Env["DOCKER_HOST"] = "tcp://docker.example:2375"
		})
	assert.NilError(t, err)
	main := v1.GetMainContainer(workload)
	assert.Equal(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).env[main]["DOCKER_HOST"], "tcp://docker.example:2375")

	delete(workload.Spec.Env, "DOCKER_HOST")
	v1.SetAnnotation(workload, v1.EnvToBeRemovedAnnotation, `["DOCKER_HOST"]`)
	r := DispatcherReconciler{}
	assert.NilError(t, r.applyWorkloadSpecToObject(context.Background(), nil, obj, workload, workspace,
		renderCases[common.PytorchJobKind].rt, nil))
	assert.Equal(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).env[main]["DOCKER_HOST"], "unix:///var/run/dind/docker.sock")

	// One the workload still sets is kept.
	workload.Spec.Env["DOCKER_HOST"] = "tcp://docker.example:2376"
	v1.RemoveAnnotation(workload, v1.EnvToBeRemovedAnnotation)
	assert.NilError(t, r.applyWorkloadSpecToObject(context.Background(), nil, obj, workload, workspace,
		renderCases[common.PytorchJobKind].rt, nil))
	assert.Equal(t, shapeOf(t, obj, podSpecPath(workload, &spec)...).env[main]["DOCKER_HOST"], "tcp://docker.example:2376")
}

// Applying Docker in Pod to an object it was already applied to changes nothing: the daemon,
// the volumes, the mounts and the environment are each there once.
func TestDockerInPodAppliedTwiceChangesNothing(t *testing.T) {
	commonconfig.SetValue("workload.dind_image", "example/docker:dind")
	defer commonconfig.SetValue("workload.dind_image", "")
	cases := map[string]struct {
		workspace *v1.Workspace
		mutate    func(*v1.Workload)
	}{
		"daemon sidecar": {sandboxRootWorkspace(), func(w *v1.Workload) {
			dockerOnAuthorized(w)
			podNetwork(w)
		}},
		"node socket": {jobutils.TestWorkspaceData.DeepCopy(), func(w *v1.Workload) {
			dockerOn(w)
			kubeSchedulerPlacement(w)
		}},
		"off": {sandboxRootWorkspace(), nil},
	}
	for name, tc := range cases {
		for _, kind := range []string{common.PytorchJobKind, common.DeploymentKind, common.SandboxKind} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				obj, workload, spec, err := renderWorkloadErr(t, kind, tc.workspace, nil, tc.mutate)
				assert.NilError(t, err)
				once := obj.DeepCopy()
				assert.NilError(t, applyDockerInPod(obj, workload, &spec, 0))
				assert.DeepEqual(t, obj.Object, once.Object)
			})
		}
	}
	// A CI/CD pod whose template carries the daemon: with Docker in Pod off, and with it on on
	// external capacity, where the template's daemon gives way to the node's socket.
	for _, tc := range []struct {
		value    string
		external bool
	}{{value: "false"}, {value: v1.TrueStr, external: true}} {
		obj, w, spec := dockerRunnerObject(), dockerRunnerWorkload(tc.value), ephemeralRunnerSpec()
		if tc.external {
			kubeSchedulerPlacement(w)
		}
		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		assert.Assert(t, !reflect.DeepEqual(obj.Object, dockerRunnerObject().Object))
		once := obj.DeepCopy()
		assert.NilError(t, applyDockerInPod(obj, w, &spec, 0))
		assert.DeepEqual(t, obj.Object, once.Object)
	}
}

// A Sandbox on a kubelet node keeps its own containers unprivileged; only the daemon sidecar is
// privileged, and the pod carries the label the sandbox admission policy exempts.
func TestDockerInPodOnNativeSandbox(t *testing.T) {
	obj, workload, spec, err := renderWorkloadErr(t, common.SandboxKind, sandboxRootWorkspace(), nil, dockerOnAuthorized)
	assert.NilError(t, err)
	s := shapeOf(t, obj, podSpecPath(workload, &spec)...)
	for name, c := range s.raw {
		sc, _ := c["securityContext"].(map[string]interface{})
		assert.Equal(t, sc["privileged"], name == "dind", "container %s", name)
	}
	labels, _, err := unstructured.NestedStringMap(obj.Object,
		append(append([]string{}, spec.TemplatePath()...), "metadata", "labels")...)
	assert.NilError(t, err)
	assert.Equal(t, labels[SandboxPrivilegedPodLabel], v1.TrueStr)

	// Without Docker in Pod the Sandbox has neither.
	obj, workload, spec, err = renderWorkloadErr(t, common.SandboxKind, sandboxRootWorkspace(), nil, nil)
	assert.NilError(t, err)
	s = shapeOf(t, obj, podSpecPath(workload, &spec)...)
	_, hasDind := s.raw["dind"]
	assert.Assert(t, !hasDind)
	labels, _, err = unstructured.NestedStringMap(obj.Object,
		append(append([]string{}, spec.TemplatePath()...), "metadata", "labels")...)
	assert.NilError(t, err)
	_, hasLabel := labels[SandboxPrivilegedPodLabel]
	assert.Assert(t, !hasLabel)
}

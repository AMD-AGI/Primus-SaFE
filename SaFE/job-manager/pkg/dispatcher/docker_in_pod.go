/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilversion "k8s.io/apimachinery/pkg/util/version"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

const (
	// dindContainer is the Docker daemon native sidecar, in the CI/CD templates and in the pods
	// Docker in Pod adds it to.
	dindContainer = cicdProxyDindContainer
	// dindExternalsContainer copies the runner externals for the daemon in the CI/CD templates.
	dindExternalsContainer = "init-dind-externals"
	// dindSockVolume is the emptyDir the daemon shares its socket through.
	dindSockVolume = "dind-sock"
	// dindExternalsVolume holds the runner externals in the CI/CD templates.
	dindExternalsVolume = "dind-externals"
	// dindSockDir is where a pod without a templated daemon mounts dindSockVolume.
	dindSockDir = "/var/run/dind"
	// dockerSocketVolume is the hostPath volume of the node's per-pod Docker socket.
	dockerSocketVolume = "docker-sock"
	// dockerSocketPath is the Docker socket, on an external node and in the container.
	dockerSocketPath = "/var/run/docker.sock"

	dockerHostEnv = "DOCKER_HOST"
	// runnerWaitDockerEnv makes a GitHub runner wait for the daemon before it takes a job.
	runnerWaitDockerEnv = "RUNNER_WAIT_FOR_DOCKER_IN_SECONDS"
	// dindSocketGroup owns the socket of the daemon sidecar applyDockerInPod adds, and is a
	// supplemental group of its pod. It is the group the CI/CD templates give their daemon's socket.
	dindSocketGroup = int64(123)
	// dindSidecarKubeVersion is the first Kubernetes version that keeps an init container with
	// restartPolicy Always running beside the main containers by default.
	dindSidecarKubeVersion = "1.29"
)

// dindLimitedResources are the resources the daemon sidecar is limited in, as the main container is.
var dindLimitedResources = []string{
	string(corev1.ResourceCPU), string(corev1.ResourceMemory), string(corev1.ResourceEphemeralStorage),
}

// dindProxyEnv are the env a Docker daemon takes the proxy of its image pulls from.
var dindProxyEnv = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"}

// applyDockerInPod gives the pod of one resource spec the Docker endpoint the workload asks for
// (commonworkload.DockerInPod), or takes the template's away:
//   - off: a templated Docker daemon (the CI/CD templates) is removed with its volumes and env.
//   - on, external capacity: the main container mounts the node's per-pod Docker socket; a
//     templated daemon is removed, since the provider refuses privileged containers.
//   - on, kubelet node: the templated daemon of a CI/CD kind is kept as it is. A pod of another
//     kind needs the mark that records workload/privileged: with it, a daemon the pod already
//     carries is kept, and a pod without one gets a privileged daemon sidecar that sees the main
//     container's volumes. The sidecar is limited as the main container is, and its socket
//     belongs to a supplemental group of the pod.
//
// The scale set's own pod is left alone: its setting is for the jobs it starts. So is a pod of
// another CI/CD kind whose template declares no daemon.
func applyDockerInPod(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, resourceId int) error {
	if commonworkload.IsCICDScalingRunnerSet(workload) {
		return nil
	}
	initPath := podSpecPath(workload, resourceSpec, "initContainers")
	inits, _, err := jobutils.NestedSlice(obj.Object, initPath)
	if err != nil {
		return err
	}
	templated := hasNamedItem(inits, dindContainer)
	// A CI/CD kind runs Docker only where its template declares the daemon.
	if !templated && commonworkload.HasPrivilegedTemplate(workload) {
		return nil
	}
	switch {
	case !commonworkload.DockerInPod(workload):
		if !templated {
			return nil
		}
		return removeDockerDaemon(obj, workload, resourceSpec,
			[]string{dindContainer, dindExternalsContainer}, []string{dindSockVolume, dindExternalsVolume},
			[]string{dockerHostEnv, runnerWaitDockerEnv})
	case isExternalWorkload(workload):
		if templated {
			if err = removeDockerDaemon(obj, workload, resourceSpec,
				[]string{dindContainer}, []string{dindSockVolume}, nil); err != nil {
				return err
			}
		}
		return mountDockerEndpoint(obj, workload, resourceSpec, resourceId,
			buildHostPathVolume(dockerSocketVolume, dockerSocketPath, "Socket"), dockerSocketPath, dockerSocketPath, nil)
	case templated && commonworkload.HasPrivilegedTemplate(workload):
		return nil
	}
	if v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) != v1.TrueStr {
		return fmt.Errorf("the workload was not authorized for the privileged Docker daemon that " +
			"Docker in Pod runs on a node without a per-pod Docker socket")
	}
	if templated {
		return nil
	}
	socket := dindSockDir + "/docker.sock"
	sidecar := map[string]interface{}{
		"name":          dindContainer,
		"image":         commonconfig.GetDindImage(),
		"restartPolicy": "Always",
		"args": []interface{}{"dockerd", "--host=unix://" + socket,
			"--group=" + strconv.FormatInt(dindSocketGroup, 10)},
		"securityContext": map[string]interface{}{
			"privileged": true,
			"runAsUser":  int64(0),
			"runAsGroup": int64(0),
		},
		"startupProbe": map[string]interface{}{
			"exec": map[string]interface{}{
				"command": []interface{}{"docker", "--host=unix://" + socket, "info"},
			},
			"failureThreshold": int64(24),
			"periodSeconds":    int64(5),
		},
	}
	if err = mountDockerEndpoint(obj, workload, resourceSpec, resourceId,
		map[string]interface{}{"name": dindSockVolume, "emptyDir": map[string]interface{}{}},
		dindSockDir, socket, sidecar); err != nil {
		return err
	}
	if err = addDockerSocketGroup(obj, workload, resourceSpec); err != nil {
		return err
	}
	if err = alignDockerDaemonLimits(obj, workload, resourceSpec, resourceId); err != nil {
		return err
	}
	return alignDockerDaemonProxy(obj, workload, resourceSpec, resourceId)
}

// addDockerSocketGroup puts the pod's containers in the group that owns the daemon's socket, so a
// main container that does not run as root reaches the daemon.
func addDockerSocketGroup(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	path := podSpecPath(workload, resourceSpec, "securityContext")
	securityContext, found, err := jobutils.NestedMap(obj.Object, path)
	if err != nil {
		return err
	}
	if !found {
		securityContext = map[string]interface{}{}
	}
	groups, _ := securityContext["supplementalGroups"].([]interface{})
	if containsSupplementalGroup(groups, dindSocketGroup) {
		return nil
	}
	securityContext["supplementalGroups"] = append(groups, dindSocketGroup)
	return jobutils.SetNestedField(obj.Object, securityContext, path)
}

// restoreDockerHost points the main container's DOCKER_HOST at the Docker endpoint applyDockerInPod
// mounted into it, when the container sets none. A main container that sets one, and one without
// that mount, are left as they are.
func restoreDockerHost(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, resourceId int) error {
	if !commonworkload.DockerInPod(workload) {
		return nil
	}
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil || len(containers) == 0 {
		return err
	}
	index := 0
	mainName := commonworkload.GetMainContainer(workload, workload.SpecKind(), resourceId)
	for i := range containers {
		if container, ok := containers[i].(map[string]interface{}); ok && container["name"] == mainName {
			index = i
			break
		}
	}
	main, ok := containers[index].(map[string]interface{})
	if !ok {
		return nil
	}
	if envs, _ := main["env"].([]interface{}); hasEnvName(envs, dockerHostEnv) {
		return nil
	}
	socket := ""
	mounts, _ := main["volumeMounts"].([]interface{})
	for _, raw := range mounts {
		mount, _ := raw.(map[string]interface{})
		switch {
		case mount["name"] == dindSockVolume && mount["mountPath"] == dindSockDir:
			socket = dindSockDir + "/docker.sock"
		case mount["name"] == dockerSocketVolume && mount["mountPath"] == dockerSocketPath:
			socket = dockerSocketPath
		}
	}
	if socket == "" {
		return nil
	}
	setEnvValue(main, dockerHostEnv, "unix://"+socket)
	containers[index] = main
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// alignDockerDaemonLimits limits the daemon sidecar applyDockerInPod adds to the cpu, memory and
// ephemeral storage the main container is limited to, with no requests of its own, so the pod
// requests what the workload asks for. A pod without that sidecar, and a CI/CD kind, whose daemon
// is its template's, are left as they are.
func alignDockerDaemonLimits(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, resourceId int) error {
	inits, initPath, main, err := dockerDaemonPod(obj, workload, resourceSpec, resourceId)
	if err != nil || inits == nil {
		return err
	}
	mainLimits, _, _ := unstructured.NestedMap(main, "resources", "limits")
	limits, requests := map[string]interface{}{}, map[string]interface{}{}
	for _, name := range dindLimitedResources {
		if value, ok := mainLimits[name]; ok {
			limits[name] = value
			requests[name] = "0"
		}
	}
	for i := range inits {
		daemon, ok := inits[i].(map[string]interface{})
		if !ok || daemon["name"] != dindContainer {
			continue
		}
		if len(limits) == 0 {
			delete(daemon, "resources")
		} else {
			daemon["resources"] = map[string]interface{}{"limits": limits, "requests": requests}
		}
		inits[i] = daemon
	}
	return jobutils.SetNestedField(obj.Object, inits, initPath)
}

// alignDockerDaemonProxy gives the daemon sidecar applyDockerInPod adds the proxy env of the main
// container and no other proxy env, so the daemon pulls images through the proxy the workload
// sets. A pod without that sidecar, and a CI/CD kind, are left as they are.
func alignDockerDaemonProxy(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, resourceId int) error {
	inits, initPath, main, err := dockerDaemonPod(obj, workload, resourceSpec, resourceId)
	if err != nil || inits == nil {
		return err
	}
	isProxy := func(raw interface{}) bool {
		env, _ := raw.(map[string]interface{})
		name, _ := env["name"].(string)
		return slices.Contains(dindProxyEnv, name)
	}
	mainEnvs, _ := main["env"].([]interface{})
	proxy := dockerDaemonProxyRefs(main, mainEnvs)
	for _, raw := range mainEnvs {
		if isProxy(raw) {
			proxy = append(proxy, runtime.DeepCopyJSONValue(raw))
		}
	}
	for i := range inits {
		daemon, ok := inits[i].(map[string]interface{})
		if !ok || daemon["name"] != dindContainer {
			continue
		}
		envs, _ := daemon["env"].([]interface{})
		kept := make([]interface{}, 0, len(envs)+len(proxy))
		for _, raw := range envs {
			if !isProxy(raw) {
				kept = append(kept, raw)
			}
		}
		if kept = append(kept, proxy...); len(kept) == 0 {
			delete(daemon, "env")
		} else {
			daemon["env"] = kept
		}
		inits[i] = daemon
	}
	return jobutils.SetNestedField(obj.Object, inits, initPath)
}

// dockerDaemonProxyRefs returns, for each Secret and ConfigMap the main container takes env from
// and each proxy env its env does not set, an env that takes the value from that source when the
// source has it. They are in the order of the sources, so the source the main container takes a
// name from is the one the daemon takes it from.
func dockerDaemonProxyRefs(main map[string]interface{}, mainEnvs []interface{}) []interface{} {
	var refs []interface{}
	sources, _ := main["envFrom"].([]interface{})
	for _, raw := range sources {
		source, _ := raw.(map[string]interface{})
		prefix, _ := source["prefix"].(string)
		keyRef := "secretKeyRef"
		sourceName, found, _ := unstructured.NestedString(source, "secretRef", "name")
		if !found {
			keyRef = "configMapKeyRef"
			sourceName, found, _ = unstructured.NestedString(source, "configMapRef", "name")
		}
		if !found {
			continue
		}
		for _, name := range dindProxyEnv {
			key, ok := strings.CutPrefix(name, prefix)
			if !ok || key == "" || hasEnvName(mainEnvs, name) {
				continue
			}
			refs = append(refs, map[string]interface{}{"name": name, "valueFrom": map[string]interface{}{
				keyRef: map[string]interface{}{"name": sourceName, "key": key, "optional": true}}})
		}
	}
	return refs
}

// checkDockerDaemonSidecar refuses a pod that carries the daemon sidecar applyDockerInPod adds
// when the cluster is older than dindSidecarKubeVersion. A pod without that sidecar is admitted
// without asking the cluster for its version.
func checkDockerDaemonSidecar(clientSets *syncer.ClusterClientSets, obj *unstructured.Unstructured,
	workload *v1.Workload, resourceSpec *v1.ResourceSpec, resourceId int) error {
	inits, _, _, err := dockerDaemonPod(obj, workload, resourceSpec, resourceId)
	if err != nil {
		return err
	}
	sidecar := false
	for _, raw := range inits {
		init, _ := raw.(map[string]interface{})
		sidecar = sidecar || init["name"] == dindContainer && init["restartPolicy"] == string(corev1.ContainerRestartPolicyAlways)
	}
	if !sidecar {
		return nil
	}
	if clientSets == nil || clientSets.ClientFactory() == nil || clientSets.ClientFactory().ClientSet() == nil {
		return fmt.Errorf("no client to read the Kubernetes version of the cluster with")
	}
	info, err := clientSets.ClientFactory().ClientSet().Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("failed to read the Kubernetes version of the cluster: %v", err)
	}
	current, err := utilversion.ParseGeneric(info.GitVersion)
	if err != nil {
		return fmt.Errorf("failed to read the Kubernetes version of the cluster: %v", err)
	}
	if !current.AtLeast(utilversion.MustParseGeneric(dindSidecarKubeVersion)) {
		return commonerrors.NewInternalError(fmt.Sprintf("Docker in Pod runs its daemon as a sidecar init container, "+
			"which takes Kubernetes %s or later; the cluster runs %s", dindSidecarKubeVersion, info.GitVersion))
	}
	return nil
}

// dockerDaemonPod returns the init containers of a pod that carries the daemon sidecar
// applyDockerInPod adds, their path, and the pod's main container. inits is nil for a pod without
// that sidecar and for a CI/CD kind, whose daemon is its template's.
func dockerDaemonPod(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec,
	resourceId int) (inits []interface{}, initPath []string, main map[string]interface{}, err error) {
	if commonworkload.HasPrivilegedTemplate(workload) || !commonworkload.DockerInPod(workload) {
		return nil, nil, nil, nil
	}
	initPath = podSpecPath(workload, resourceSpec, "initContainers")
	inits, _, err = jobutils.NestedSlice(obj.Object, initPath)
	if err != nil || !hasNamedItem(inits, dindContainer) {
		return nil, nil, nil, err
	}
	containers, _, err := getContainers(workload, obj, *resourceSpec)
	if err != nil || len(containers) == 0 {
		return nil, nil, nil, err
	}
	main, _ = containers[0].(map[string]interface{})
	mainName := commonworkload.GetMainContainer(workload, workload.SpecKind(), resourceId)
	for i := range containers {
		if container, ok := containers[i].(map[string]interface{}); ok && container["name"] == mainName {
			main = container
			break
		}
	}
	return inits, initPath, main, nil
}

// removeDockerDaemon removes the named init containers and volumes from the pod, the mounts of
// those volumes from every container and init container, and the named env from them. An env the
// workload sets itself is kept, and so is a Secret of the workload that has one of the volume
// names, with its mount.
func removeDockerDaemon(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec,
	containerNames, volumeNames, envNames []string) error {
	templateEnv := make([]string, 0, len(envNames))
	for _, name := range envNames {
		if _, set := workload.Spec.Env[name]; !set {
			templateEnv = append(templateEnv, name)
		}
	}
	envNames = templateEnv
	named := func(names []string, item map[string]interface{}) bool {
		for _, name := range names {
			if item["name"] == name {
				return true
			}
		}
		return false
	}
	for _, field := range []string{"initContainers", "containers", "volumes"} {
		path := podSpecPath(workload, resourceSpec, field)
		entries, found, err := jobutils.NestedSlice(obj.Object, path)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		kept := make([]interface{}, 0, len(entries))
		for _, entry := range entries {
			item, ok := entry.(map[string]interface{})
			if !ok {
				kept = append(kept, entry)
				continue
			}
			if field == "volumes" {
				if _, secret := item["secret"]; secret || !named(volumeNames, item) {
					kept = append(kept, item)
				}
				continue
			}
			if field == "initContainers" && named(containerNames, item) {
				continue
			}
			if mounts, ok := item["volumeMounts"].([]interface{}); ok {
				left := make([]interface{}, 0, len(mounts))
				for _, raw := range mounts {
					if mount, ok := raw.(map[string]interface{}); ok && named(volumeNames, mount) &&
						!isSecretMount(mount) {
						continue
					}
					left = append(left, raw)
				}
				item["volumeMounts"] = left
			}
			updateContainerEnv(nil, item, envNames)
			kept = append(kept, item)
		}
		if err = jobutils.SetNestedField(obj.Object, kept, path); err != nil {
			return err
		}
	}
	return nil
}

// mountDockerEndpoint adds volume to the pod, mounts it into the main container at mountPath and
// points the container's DOCKER_HOST at socket, unless the container already sets one. A main
// container that already mounts the volume, or the same host path, at mountPath is left as it is;
// one that mounts another volume there is refused. When sidecar is given it
// is appended to the init containers with the volume and a copy of the main container's mounts,
// so the paths the main container names in a bind mount exist in the daemon as well.
func mountDockerEndpoint(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec,
	resourceId int, volume interface{}, mountPath, socket string, sidecar map[string]interface{}) error {
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil {
		return err
	}
	index := 0
	mainName := commonworkload.GetMainContainer(workload, workload.SpecKind(), resourceId)
	for i := range containers {
		if container, ok := containers[i].(map[string]interface{}); ok && container["name"] == mainName {
			index = i
			break
		}
	}
	main, ok := containers[index].(map[string]interface{})
	if !ok {
		return fmt.Errorf("%v: expected an object", path)
	}
	mounts, _ := main["volumeMounts"].([]interface{})
	volumeName, _ := volume.(map[string]interface{})["name"].(string)
	volumesPath := podSpecPath(workload, resourceSpec, "volumes")
	volumes, _, err := jobutils.NestedSlice(obj.Object, volumesPath)
	if err != nil {
		return err
	}
	for _, raw := range volumes {
		existing, ok := raw.(map[string]interface{})
		if ok && existing["name"] == volumeName && !isEndpointVolume(existing, volume.(map[string]interface{})) {
			return fmt.Errorf("the workload has a volume named %s, such as a Secret of that name, "+
				"which is the name of the volume Docker in Pod mounts its endpoint from", volumeName)
		}
	}
	for _, raw := range mounts {
		mount, ok := raw.(map[string]interface{})
		if !ok || mount["mountPath"] != mountPath {
			continue
		}
		if mount["name"] == volumeName || sameHostPath(volumes, mount["name"], volume) {
			return nil
		}
		return fmt.Errorf("the main container mounts volume %v at %s, where Docker in Pod mounts its endpoint",
			mount["name"], mountPath)
	}
	endpoint := map[string]interface{}{"name": volumeName, "mountPath": mountPath}
	if sidecar != nil {
		sidecar["volumeMounts"] = append(append([]interface{}{}, mounts...), endpoint)
		initPath := podSpecPath(workload, resourceSpec, "initContainers")
		inits, _, err := jobutils.NestedSlice(obj.Object, initPath)
		if err != nil {
			return err
		}
		if err = jobutils.SetNestedField(obj.Object, append(inits, sidecar), initPath); err != nil {
			return err
		}
	}
	main["volumeMounts"] = append(mounts, endpoint)
	if envs, _ := main["env"].([]interface{}); !hasEnvName(envs, dockerHostEnv) {
		setEnvValue(main, dockerHostEnv, "unix://"+socket)
	}
	containers[index] = main
	if err = jobutils.SetNestedField(obj.Object, containers, path); err != nil {
		return err
	}
	if hasNamedItem(volumes, volumeName) {
		return nil
	}
	return jobutils.SetNestedField(obj.Object, append(volumes, volume), volumesPath)
}

// isEndpointVolume reports whether existing is a volume of the kind endpoint is: a hostPath of
// the same path, or an emptyDir.
func isEndpointVolume(existing, endpoint map[string]interface{}) bool {
	if want, found, _ := unstructured.NestedString(endpoint, "hostPath", "path"); found {
		path, _, _ := unstructured.NestedString(existing, "hostPath", "path")
		return path == want
	}
	_, emptyDir := existing["emptyDir"]
	return emptyDir
}

// isSecretMount reports whether mount is where a Secret of the workload named as its volume is
// mounted.
func isSecretMount(mount map[string]interface{}) bool {
	name, _ := mount["name"].(string)
	return mount["mountPath"] == common.SecretPath+"/"+name
}

// sameHostPath reports whether the volume called name in volumes is a hostPath volume of the path
// endpoint is one of.
func sameHostPath(volumes []interface{}, name, endpoint interface{}) bool {
	want, found, _ := unstructured.NestedString(endpoint.(map[string]interface{}), "hostPath", "path")
	if !found {
		return false
	}
	for _, raw := range volumes {
		volume, ok := raw.(map[string]interface{})
		if !ok || volume["name"] != name {
			continue
		}
		path, _, _ := unstructured.NestedString(volume, "hostPath", "path")
		return path == want
	}
	return false
}

// dockerDaemonSidecar reports whether the workload's pods run the privileged Docker daemon that
// applyDockerInPod adds on a kubelet node.
func dockerDaemonSidecar(workload *v1.Workload) bool {
	return commonworkload.DockerInPod(workload) && !isExternalWorkload(workload) &&
		v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) == v1.TrueStr
}

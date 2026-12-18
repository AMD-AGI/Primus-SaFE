/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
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
)

// applyDockerInPod gives the pod of one resource spec the Docker endpoint the workload asks for
// (commonworkload.DockerInPod), or takes the template's away:
//   - off: a templated Docker daemon (the CI/CD templates) is removed with its volumes and env.
//   - on, external capacity: the main container mounts the node's per-pod Docker socket; a
//     templated daemon is removed, since the provider refuses privileged containers.
//   - on, kubelet node: a templated daemon is kept as it is; a pod without one gets a privileged
//     daemon sidecar that sees the main container's volumes, which needs the mark the apiserver
//     sets for workload/privileged.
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
	case templated:
		return nil
	}
	if v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) != v1.TrueStr {
		return fmt.Errorf("the workload was not authorized for the privileged Docker daemon that " +
			"Docker in Pod runs on a node without a per-pod Docker socket")
	}
	socket := dindSockDir + "/docker.sock"
	args := []interface{}{"dockerd", "--host=unix://" + socket}
	if commonworkload.IsEnabledHostNetwork(workload, resourceId) {
		// The pod's network namespace is the node's: the daemon must not create its bridge or
		// write iptables rules there. Containers it starts use the host network.
		args = append(args, "--bridge=none", "--iptables=false", "--ip6tables=false")
	}
	sidecar := map[string]interface{}{
		"name":          dindContainer,
		"image":         commonconfig.GetDindImage(),
		"restartPolicy": "Always",
		"args":          args,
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
	return mountDockerEndpoint(obj, workload, resourceSpec, resourceId,
		map[string]interface{}{"name": dindSockVolume, "emptyDir": map[string]interface{}{}},
		dindSockDir, socket, sidecar)
}

// removeDockerDaemon removes the named init containers and volumes from the pod, the mounts of
// those volumes from every container and init container, and the named env from them.
func removeDockerDaemon(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec,
	containerNames, volumeNames, envNames []string) error {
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
				if !named(volumeNames, item) {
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
					if mount, ok := raw.(map[string]interface{}); ok && named(volumeNames, mount) {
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
// container that already mounts something at mountPath is left as it is. When sidecar is given it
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
	for _, raw := range mounts {
		if mount, ok := raw.(map[string]interface{}); ok && mount["mountPath"] == mountPath {
			return nil
		}
	}
	volumeName, _ := volume.(map[string]interface{})["name"].(string)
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
	volumesPath := podSpecPath(workload, resourceSpec, "volumes")
	volumes, _, err := jobutils.NestedSlice(obj.Object, volumesPath)
	if err != nil {
		return err
	}
	if hasNamedItem(volumes, volumeName) {
		return nil
	}
	return jobutils.SetNestedField(obj.Object, append(volumes, volume), volumesPath)
}

// dockerDaemonSidecar reports whether the workload's pods run the privileged Docker daemon that
// applyDockerInPod adds on a kubelet node.
func dockerDaemonSidecar(workload *v1.Workload) bool {
	return commonworkload.DockerInPod(workload) && !isExternalWorkload(workload) &&
		v1.GetAnnotation(workload, v1.WorkloadDockerInPodAuthzAnnotation) == v1.TrueStr
}

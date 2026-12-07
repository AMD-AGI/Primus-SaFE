/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// sandboxCapabilities is everything a Sandbox container keeps after dropping ALL.
// Sandboxes run as root so that a session can install packages and run services:
// apt and dpkg chown and chmod files (CHOWN, DAC_OVERRIDE, FOWNER, FSETID), su and
// service start-up switch to a service user (SETUID, SETGID), root signals that
// user's processes (KILL), servers bind low ports (NET_BIND_SERVICE) and PAM writes
// audit records (AUDIT_WRITE). Dropped from the runtime default: NET_RAW, MKNOD,
// SYS_CHROOT, SETPCAP and SETFCAP. The cluster's sandbox-pod-guardrails
// ValidatingAdmissionPolicy allows exactly this list.
var sandboxCapabilities = []interface{}{
	"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL",
	"NET_BIND_SERVICE", "SETGID", "SETUID",
}

// sandboxMainContainerCapabilities is what the main container of a Sandbox with
// on-demand egress control keeps on top of sandboxCapabilities. Its command runs
// through the envd egress launcher (sandboxEgressLauncher), which leaves NET_ADMIN and
// NET_RAW only to a helper that changes the outbound traffic rules and drops both
// before it starts the container's program.
var sandboxMainContainerCapabilities = []interface{}{"NET_ADMIN", "NET_RAW"}

// sandboxEgressLauncher prefixes the main container command of a Sandbox with
// on-demand egress control.
var sandboxEgressLauncher = []interface{}{envdBinMount + "/envd", "--egress-launch", "--"}

// SandboxPrivilegedPodLabel marks a privileged Sandbox Pod. The sandbox-pod-guardrails
// admission policy exempts a Pod with it from the privileged, privilege escalation and
// capability checks in the namespaces its parameters list.
const SandboxPrivilegedPodLabel = "primus-safe.sandbox.privileged"

// applySandboxPodSecurity gives every Sandbox Pod the security posture the
// sandbox-pod-guardrails admission policy requires, whoever asked for the Sandbox:
// no ServiceAccount token, no host namespaces, RuntimeDefault seccomp, and on every
// container and init container no privilege, no privilege escalation and only
// sandboxCapabilities, plus sandboxMainContainerCapabilities on the main container
// whose command runs through sandboxEgressLauncher.
// It is the last Pod spec write on both paths that write one:
// last in initializeObject on create, so the privileged annotation, the external
// path, the envd injector and template layers cannot widen it, and last in
// applyWorkloadSpecToObject (through enforceSandboxPodSecurity) on sync, so
// updateHostNetwork cannot turn hostNetwork back on. Other workload kinds,
// including an Agent Sandbox PyTorchJob, are untouched.
//
// A Sandbox admitted against external capacity runs on an Autopilot virtual-kubelet
// node, whose backend refuses a manifest with any seccomp profile or any capability
// added or dropped. It gets the rest of the posture and neither of those two:
// sandboxRunsOnVirtualKubelet.
//
// A privileged Sandbox (sandboxRunsPrivileged) keeps the Pod-level posture, and its
// containers run privileged with privilege escalation and no capability restriction.
// Its Pod carries SandboxPrivilegedPodLabel; every other Sandbox Pod has the label removed.
func applySandboxPodSecurity(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	if !commonworkload.IsSandBox(workload) {
		return nil
	}
	onVirtualKubelet := sandboxRunsOnVirtualKubelet(workload)
	privileged := sandboxRunsPrivileged(workload)
	if err := setSandboxPrivilegedLabel(obj, resourceSpec, privileged); err != nil {
		return err
	}
	for field, value := range map[string]interface{}{
		"automountServiceAccountToken": false,
		"hostNetwork":                  false,
		"hostPID":                      false,
		"hostIPC":                      false,
	} {
		if err := jobutils.SetNestedField(obj.Object, value, podSpecPath(workload, resourceSpec, field)); err != nil {
			return err
		}
	}
	// Only the profile is set or removed; the Pod's other securityContext fields are kept.
	seccompPath := podSpecPath(workload, resourceSpec, "securityContext", "seccompProfile")
	if onVirtualKubelet {
		if err := removeSandboxPodSeccomp(obj, seccompPath); err != nil {
			return err
		}
	} else if err := jobutils.SetNestedField(obj.Object, map[string]interface{}{"type": "RuntimeDefault"},
		seccompPath); err != nil {
		return err
	}
	for _, field := range []string{"containers", "initContainers"} {
		if err := hardenSandboxContainers(obj, workload, resourceSpec, field, onVirtualKubelet, privileged); err != nil {
			return err
		}
	}
	return nil
}

// sandboxRunsPrivileged reports whether a Sandbox's containers run privileged: the
// Workload asks for privileged mode, which its creation was authorized for, and its Pod
// does not go to a virtual-kubelet node.
func sandboxRunsPrivileged(workload *v1.Workload) bool {
	return v1.IsPrivileged(workload) && !sandboxRunsOnVirtualKubelet(workload)
}

// setSandboxPrivilegedLabel sets SandboxPrivilegedPodLabel on the Pod template when
// privileged is true and removes it otherwise. A template without metadata is given one.
func setSandboxPrivilegedLabel(obj *unstructured.Unstructured, resourceSpec *v1.ResourceSpec, privileged bool) error {
	labelsPath := append(append([]string{}, resourceSpec.TemplatePath()...), "metadata", "labels")
	labels, found, err := jobutils.NestedMap(obj.Object, labelsPath)
	if err != nil {
		return err
	}
	if !privileged {
		if !found {
			return nil
		}
		if _, ok := labels[SandboxPrivilegedPodLabel]; !ok {
			return nil
		}
		delete(labels, SandboxPrivilegedPodLabel)
		return jobutils.SetNestedField(obj.Object, labels, labelsPath)
	}
	if labels == nil {
		labels = map[string]interface{}{}
	}
	labels[SandboxPrivilegedPodLabel] = v1.TrueStr
	return jobutils.SetNestedField(obj.Object, labels, labelsPath)
}

// sandboxRunsOnVirtualKubelet reports whether a Sandbox's Pod goes to an Autopilot
// virtual-kubelet node. That is decided by the admission against external capacity
// (isExternalWorkload), the same signal that gives the Pod the virtual-kubelet
// tolerations and node pin in initializeObject, so a Pod without it cannot land there.
func sandboxRunsOnVirtualKubelet(workload *v1.Workload) bool {
	return isExternalWorkload(workload)
}

// removeSandboxPodSeccomp removes the Pod-level seccomp profile, which an earlier pass
// or the template may have set. A securityContext that is not an object is refused,
// as SetNestedField refuses it for the other backends.
func removeSandboxPodSeccomp(obj *unstructured.Unstructured, seccompPath []string) error {
	scPath := seccompPath[:len(seccompPath)-1]
	sc, found, err := jobutils.NestedMap(obj.Object, scPath)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	delete(sc, "seccompProfile")
	return jobutils.SetNestedField(obj.Object, sc, scPath)
}

// hardenSandboxContainers sets the container-level part of applySandboxPodSecurity
// on one container list. A missing list is a no-op. Each container drops ALL and adds
// sandboxCapabilities. When the Workload turns on on-demand egress control, the main
// container of an unprivileged Sandbox off virtual-kubelet nodes also adds
// sandboxMainContainerCapabilities and its command is prefixed with
// sandboxEgressLauncher; otherwise any such prefix is removed. On a virtual-kubelet
// node the containers carry no capabilities at all instead.
// Privileged containers run privileged with privilege escalation and no capabilities field.
func hardenSandboxContainers(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, field string, onVirtualKubelet, privileged bool) error {
	path := podSpecPath(workload, resourceSpec, field)
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return nil
	}
	mainContainer := ""
	if field == "containers" {
		mainContainer = commonworkload.GetMainContainer(workload, workload.SpecKind(), 0)
	}
	egressOnDemand := !onVirtualKubelet && !privileged &&
		strings.EqualFold(workload.GetEnv(sandboxEgressOnDemandEnvName), v1.TrueStr)
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		launched := false
		if mainContainer != "" && container["name"] == mainContainer {
			launched = setSandboxEgressLauncher(container, egressOnDemand)
		}
		sc, _ := container["securityContext"].(map[string]interface{})
		if sc == nil {
			sc = map[string]interface{}{}
		}
		sc["privileged"] = privileged
		sc["allowPrivilegeEscalation"] = privileged
		if onVirtualKubelet || privileged {
			delete(sc, "capabilities")
		} else {
			add := append([]interface{}{}, sandboxCapabilities...)
			if launched {
				add = append(add, sandboxMainContainerCapabilities...)
			}
			sc["capabilities"] = map[string]interface{}{
				"drop": []interface{}{"ALL"},
				"add":  add,
			}
		}
		// A container-level profile would override the Pod's RuntimeDefault.
		delete(sc, "seccompProfile")
		container["securityContext"] = sc
		containers[i] = container
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// setSandboxEgressLauncher prefixes the container command with sandboxEgressLauncher
// when want is set and the container has a command, and removes the prefix otherwise.
// It reports whether the prefix is set.
func setSandboxEgressLauncher(container map[string]interface{}, want bool) bool {
	command, _ := container["command"].([]interface{})
	n := len(sandboxEgressLauncher)
	prefixed := len(command) >= n && fmt.Sprint(command[:n]) == fmt.Sprint(sandboxEgressLauncher)
	if prefixed {
		command = command[n:]
	}
	on := want && len(command) > 0
	switch {
	case on:
		container["command"] = append(append([]interface{}{}, sandboxEgressLauncher...), command...)
	case prefixed && len(command) > 0:
		container["command"] = command
	case prefixed:
		delete(container, "command")
	}
	return on
}

// enforceSandboxPodSecurity applies applySandboxPodSecurity to every resource spec
// of a Sandbox object that is being synced. A resource spec whose pod is missing is
// refused, as in initializeObject, instead of being left without the posture.
func enforceSandboxPodSecurity(obj *unstructured.Unstructured, workload *v1.Workload, rt *v1.ResourceTemplate) error {
	if !commonworkload.IsSandBox(workload) || rt == nil {
		return nil
	}
	for i := range rt.Spec.ResourceSpecs {
		if i >= len(workload.Spec.Resources) {
			break
		}
		spec := &rt.Spec.ResourceSpecs[i]
		if len(spec.PrePaths) > 0 {
			if _, found, err := jobutils.NestedField(obj.Object, spec.PrePaths); err != nil || !found {
				return sandboxMissingPodError(spec, err)
			}
		}
		if err := applySandboxPodSecurity(obj, workload, spec); err != nil {
			return err
		}
	}
	return nil
}

// sandboxMissingPodError reports a Sandbox object with nothing at a resource spec's
// PrePaths, so that the dispatch fails instead of producing a Pod without the posture.
func sandboxMissingPodError(spec *v1.ResourceSpec, err error) error {
	if err != nil {
		return fmt.Errorf("sandbox template has no valid object at %v: %v", spec.PrePaths, err)
	}
	return fmt.Errorf("sandbox template has no object at %v", spec.PrePaths)
}

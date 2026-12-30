/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dispatcher

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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

// SandboxPrivilegedPodLabel marks a privileged Sandbox Pod. The sandbox-pod-guardrails
// admission policy exempts a Pod with it from the privileged, privilege escalation and
// capability checks in the namespaces its parameters list.
const SandboxPrivilegedPodLabel = "primus-safe.sandbox.privileged"

const (
	// egressControlAnnotation on a Sandbox Workload asks for the egress sidecar.
	egressControlAnnotation = v1.WorkloadEgressControlAnnotation
	// egressSidecarName is the native sidecar that owns the Pod's egress rules.
	egressSidecarName = "egress-sidecar"
	// egressSidecarEnvName tells envd in the other containers where the sidecar listens.
	egressSidecarEnvName = "AGENT_SANDBOX_EGRESS_SIDECAR"
	egressSidecarAddr    = "127.0.0.1:18081"
	// egressSidecarScript runs envd from the envd-injector image. The binaries are copied
	// into the sidecar's own root filesystem, which no other container can write;
	// the iptables binaries load their musl loader from envdBinMount and lock /run/xtables.lock.
	egressSidecarScript = `set -e
mkdir -p /run ` + envdBinMount + `
cp /iptables ` + envdBinMount + `/iptables
cp /iptables ` + envdBinMount + `/ip6tables
ln -sf iptables ` + envdBinMount + `/iptables-legacy
ln -sf ip6tables ` + envdBinMount + `/ip6tables-legacy
cp /musl-ld.so ` + envdBinMount + `/ld-musl-x86_64.so.1
ln -sf ld-musl-x86_64.so.1 ` + envdBinMount + `/libc.musl-x86_64.so.1
export PATH=` + envdBinMount + `
exec /envd --egress-sidecar`
)

// egressSidecarCapabilities is everything the egress sidecar keeps after dropping ALL:
// it installs iptables rules (NET_ADMIN) and marks its upstream sockets (NET_ADMIN, NET_RAW).
// The sandbox-pod-guardrails admission policy allows them only on this init container.
var egressSidecarCapabilities = []interface{}{"NET_ADMIN", "NET_RAW"}

// egressSidecarRequests is what the egress sidecar requests. The main container
// requests that much less (reserveEgressSidecarShare).
var egressSidecarRequests = map[string]string{
	string(corev1.ResourceCPU):    "50m",
	string(corev1.ResourceMemory): "64Mi",
}

// egressSidecarStartupProbe returns the startup probe of the egress sidecar: its API answers.
// The kubelet starts the containers after the sidecar once the probe succeeds. The probe runs
// inside the sidecar, whose API listens on the Pod's loopback only.
func egressSidecarStartupProbe() map[string]interface{} {
	return map[string]interface{}{
		"exec": map[string]interface{}{
			"command": []interface{}{"wget", "-q", "-O", "/dev/null", "http://" + egressSidecarAddr + "/status"},
		},
		"periodSeconds":    int64(1),
		"timeoutSeconds":   int64(5),
		"failureThreshold": int64(60),
	}
}

// virtualKubeletEgressDrop is what every container other than the egress sidecar drops
// in a virtual-kubelet Sandbox that has the sidecar: a packet socket (NET_RAW) sends
// frames the sidecar's rules do not see.
var virtualKubeletEgressDrop = []interface{}{"NET_RAW"}

// applySandboxPodSecurity gives every Sandbox Pod the security posture the
// sandbox-pod-guardrails admission policy requires, whoever asked for the Sandbox:
// no ServiceAccount token, no host namespaces, RuntimeDefault seccomp, and on every
// container and init container no privilege, no privilege escalation and only
// sandboxCapabilities. It is the last Pod spec write on both paths that write one:
// last in initializeObject on create, so the privileged annotation, the external
// path, the envd injector and template layers cannot widen it, and last in
// applyWorkloadSpecToObject (through enforceSandboxPodSecurity) on sync, so
// updateHostNetwork cannot turn hostNetwork back on. Other workload kinds,
// including an Agent Sandbox PyTorchJob, are untouched.
//
// A Sandbox admitted against external capacity runs on an Autopilot virtual-kubelet
// node (sandboxRunsOnVirtualKubelet). It gets the rest of the posture, no seccomp
// profile, and no capabilities field unless it has the egress sidecar: then the
// sidecar holds egressSidecarCapabilities and every other container drops
// virtualKubeletEgressDrop. A Docker-backed virtual-kubelet node admits those under
// its site's capability policy; an Apptainer-backed one refuses a Pod that adds or
// drops any capability.
//
// A privileged Sandbox (sandboxRunsPrivileged) keeps the Pod-level posture, and its
// containers run privileged with privilege escalation and no capability restriction.
// Its Pod carries SandboxPrivilegedPodLabel; every other Sandbox Pod has the label removed.
//
// A Sandbox with the Docker daemon sidecar of Docker in Pod (dockerDaemonSidecar) carries the
// label as well, and the sidecar keeps its privileged security context; the Sandbox's own
// containers get the posture above.
func applySandboxPodSecurity(obj *unstructured.Unstructured, workload *v1.Workload, resourceSpec *v1.ResourceSpec) error {
	if !commonworkload.IsSandBox(workload) {
		return nil
	}
	onVirtualKubelet := sandboxRunsOnVirtualKubelet(workload)
	privileged := sandboxRunsPrivileged(workload)
	// The Docker daemon sidecar of Docker in Pod is privileged, so its Pod needs the label too.
	if err := setSandboxPrivilegedLabel(obj, resourceSpec, privileged || dockerDaemonSidecar(workload)); err != nil {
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
	egress, err := setEgressSidecar(obj, workload, resourceSpec)
	if err != nil {
		return err
	}
	for _, field := range []string{"containers", "initContainers"} {
		if err := hardenSandboxContainers(obj, workload, resourceSpec, field, onVirtualKubelet, privileged, egress); err != nil {
			return err
		}
	}
	return nil
}

// setEgressSidecar adds the egress sidecar after envd-injector, and points the containers'
// envd at it, when the Workload carries egressControlAnnotation and the Pod has
// envd-injector, whose image the sidecar runs, the session identity volume and the
// Router public key. The sidecar mounts no volume another
// container can write, and the containers after it start once its startup probe
// succeeds. In a privileged Sandbox every container, the sidecar included, runs
// privileged: the other containers hold NET_ADMIN and the node filesystem as well, so the
// sidecar's rules do not bind them. Otherwise it removes both. It reports whether the
// sidecar is present.
func setEgressSidecar(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec) (bool, error) {
	initPath := podSpecPath(workload, resourceSpec, "initContainers")
	inits, _, err := jobutils.NestedSlice(obj.Object, initPath)
	if err != nil {
		return false, err
	}
	volumes, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, resourceSpec, "volumes"))
	if err != nil {
		return false, err
	}
	publicKey := workload.GetEnv(sandboxAuthPublicKeyEnvName)
	injector := -1
	kept := make([]interface{}, 0, len(inits)+1)
	for _, item := range inits {
		if init, ok := item.(map[string]interface{}); ok {
			if init["name"] == egressSidecarName {
				continue
			}
			if init["name"] == envdInjectorName {
				injector = len(kept)
			}
		}
		kept = append(kept, item)
	}
	want := v1.GetAnnotation(workload, egressControlAnnotation) == v1.TrueStr &&
		injector >= 0 && publicKey != "" && hasNamedItem(volumes, sessionIdentityVolume)
	if want {
		image, _ := kept[injector].(map[string]interface{})["image"].(string)
		requests := make(map[string]interface{}, len(egressSidecarRequests))
		for name, value := range egressSidecarRequests {
			requests[name] = value
		}
		sidecar := map[string]interface{}{
			"name":            egressSidecarName,
			"image":           image,
			"imagePullPolicy": "IfNotPresent",
			"restartPolicy":   "Always",
			"command":         []interface{}{"sh", "-c", egressSidecarScript},
			"env": []interface{}{
				map[string]interface{}{"name": sandboxAuthPublicKeyEnvName, "value": publicKey},
			},
			"volumeMounts": []interface{}{
				map[string]interface{}{"name": sessionIdentityVolume, "mountPath": sessionIdentityMount, "readOnly": true},
			},
			"resources": map[string]interface{}{
				"requests": requests,
				"limits":   map[string]interface{}{"memory": "256Mi"},
			},
			"startupProbe": egressSidecarStartupProbe(),
		}
		kept = append(kept[:injector+1], append([]interface{}{sidecar}, kept[injector+1:]...)...)
	}
	if len(kept) > 0 || len(inits) > 0 {
		if err = jobutils.SetNestedField(obj.Object, kept, initPath); err != nil {
			return false, err
		}
	}
	path := podSpecPath(workload, resourceSpec, "containers")
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil || !found {
		return want, err
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		if want {
			setEnvValue(container, egressSidecarEnvName, egressSidecarAddr)
		} else {
			removeEnvValue(container, egressSidecarEnvName)
		}
		containers[i] = container
	}
	return want, jobutils.SetNestedField(obj.Object, containers, path)
}

// removeEnvValue removes one container env entry if present.
func removeEnvValue(container map[string]interface{}, name string) {
	envs, ok := container["env"].([]interface{})
	if !ok || !hasEnvName(envs, name) {
		return
	}
	kept := make([]interface{}, 0, len(envs))
	for _, item := range envs {
		if env, ok := item.(map[string]interface{}); ok && env["name"] == name {
			continue
		}
		kept = append(kept, item)
	}
	container["env"] = kept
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
// on one container list. A missing list is a no-op. Privileged containers run privileged
// with privilege escalation and no capabilities field. When egress is true the egress
// sidecar init container gets egressSidecarCapabilities. On a virtual-kubelet node the
// other containers carry no capabilities field, or drop virtualKubeletEgressDrop when
// egress is true, instead of drop ALL plus the allow-list.
func hardenSandboxContainers(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, field string, onVirtualKubelet, privileged, egress bool) error {
	path := podSpecPath(workload, resourceSpec, field)
	containers, found, err := jobutils.NestedSlice(obj.Object, path)
	if err != nil {
		return err
	}
	if !found || len(containers) == 0 {
		return nil
	}
	for i := range containers {
		container, ok := containers[i].(map[string]interface{})
		if !ok {
			continue
		}
		sc, _ := container["securityContext"].(map[string]interface{})
		if sc == nil {
			sc = map[string]interface{}{}
		}
		// The Docker daemon sidecar keeps the security context applyDockerInPod gave it.
		if field == "initContainers" && container["name"] == dindContainer && dockerDaemonSidecar(workload) {
			continue
		}
		sc["privileged"] = privileged
		sc["allowPrivilegeEscalation"] = privileged
		if privileged || (onVirtualKubelet && !egress) {
			delete(sc, "capabilities")
		} else if egress && field == "initContainers" && container["name"] == egressSidecarName {
			sc["capabilities"] = map[string]interface{}{
				"drop": []interface{}{"ALL"},
				"add":  append([]interface{}{}, egressSidecarCapabilities...),
			}
		} else if onVirtualKubelet {
			sc["capabilities"] = map[string]interface{}{
				"drop": append([]interface{}{}, virtualKubeletEgressDrop...),
			}
		} else {
			sc["capabilities"] = map[string]interface{}{
				"drop": []interface{}{"ALL"},
				"add":  append([]interface{}{}, sandboxCapabilities...),
			}
		}
		// A container-level profile would override the Pod's RuntimeDefault.
		delete(sc, "seccompProfile")
		container["securityContext"] = sc
		containers[i] = container
	}
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// reserveEgressSidecarShare takes egressSidecarRequests out of the requests and limits
// of the main container of a Sandbox that has the egress sidecar, so the Pod requests
// what the Workload asks for, or on a virtual-kubelet node the vector its unit was
// admitted with. It follows updateContainers, which writes those onto the main
// container, the first container when none carries the main container's name. A main
// container that asks for no more than the sidecar is refused.
func reserveEgressSidecarShare(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, id int) error {
	inits, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, resourceSpec, "initContainers"))
	if err != nil || !hasNamedItem(inits, egressSidecarName) {
		return err
	}
	containers, path, err := getContainers(workload, obj, *resourceSpec)
	if err != nil || len(containers) == 0 {
		return err
	}
	index := 0
	mainName := commonworkload.GetMainContainer(workload, workload.SpecKind(), id)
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
	resources, _ := main["resources"].(map[string]interface{})
	reserved := make(map[string]interface{}, len(resources))
	for side, raw := range resources {
		values, ok := raw.(map[string]interface{})
		if !ok {
			reserved[side] = raw
			continue
		}
		left := make(map[string]interface{}, len(values))
		for name, value := range values {
			left[name] = value
		}
		for name, share := range egressSidecarRequests {
			value, stated := values[name]
			if !stated {
				continue
			}
			quantity, err := resource.ParseQuantity(fmt.Sprint(value))
			if err != nil {
				return fmt.Errorf("%s %s %q: %w", name, side, fmt.Sprint(value), err)
			}
			sidecar := resource.MustParse(share)
			if quantity.Cmp(sidecar) <= 0 {
				return fmt.Errorf("sandbox %s %s %q leaves nothing beside the egress sidecar's %s",
					name, side, fmt.Sprint(value), share)
			}
			quantity.Sub(sidecar)
			left[name] = quantity.String()
		}
		reserved[side] = left
	}
	main["resources"] = reserved
	containers[index] = main
	return jobutils.SetNestedField(obj.Object, containers, path)
}

// withEgressSidecarShare returns the main container's limits plus egressSidecarRequests
// for a Sandbox object that has the egress sidecar: what reserveEgressSidecarShare took
// them from. Any other object's limits are returned as they are.
func withEgressSidecarShare(obj *unstructured.Unstructured, workload *v1.Workload,
	resourceSpec *v1.ResourceSpec, limits corev1.ResourceList) corev1.ResourceList {
	if !commonworkload.IsSandBox(workload) {
		return limits
	}
	inits, _, err := jobutils.NestedSlice(obj.Object, podSpecPath(workload, resourceSpec, "initContainers"))
	if err != nil || !hasNamedItem(inits, egressSidecarName) {
		return limits
	}
	whole := limits.DeepCopy()
	for name, share := range egressSidecarRequests {
		if quantity, stated := whole[corev1.ResourceName(name)]; stated {
			quantity.Add(resource.MustParse(share))
			whole[corev1.ResourceName(name)] = quantity
		}
	}
	return whole
}

// enforceSandboxPodSecurity applies applySandboxPodSecurity to every resource spec
// of a Sandbox object that is being synced, then reserveEgressSidecarShare, which
// applies once per vector updateContainers writes. A resource spec whose pod is
// missing is refused, as in initializeObject, instead of being left without the posture.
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
		if err := reserveEgressSidecarShare(obj, workload, spec, i); err != nil {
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

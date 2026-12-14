/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// podAction is what a controller event says happened to the pod it names, which decides how its uid is found.
type podAction int

const (
	// podNotNamed: the event names no pod, or there is nothing left to find.
	podNotNamed podAction = iota
	// podCreated: the controller created the pod.
	podCreated
	// podDeleted: the controller deleted the pod.
	podDeleted
	// podNamed: the event is about a pod that exists, for example one that exited or that the controller
	// failed to delete.
	podNamed
	// podNotCreated: the controller failed to create a pod of that name, so no pod has its uid.
	podNotCreated
)

const (
	// podNameRe is a pod name, a DNS subdomain.
	podNameRe = `(?P<pod>[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?)`
	// namespaceRe is a namespace name, a DNS label.
	namespaceRe = `(?P<ns>[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)`
)

// controllerPodMessage is one message format of a controller event that names a pod.
type controllerPodMessage struct {
	re *regexp.Regexp
	// action of the event, from the verb and outcome groups when the format has them.
	action func(verb, outcome string) podAction
}

func always(a podAction) func(string, string) podAction {
	return func(string, string) podAction { return a }
}

// statefulSetAction maps the verb of a StatefulSet pod event, title case in current Kubernetes and lower case in
// older releases, and its outcome to an action.
func statefulSetAction(verb, outcome string) podAction {
	failed := outcome == "failed"
	switch strings.ToLower(verb) {
	case "create":
		if failed {
			return podNotCreated
		}
		return podCreated
	case "delete":
		if failed {
			return podNamed
		}
		return podDeleted
	default:
		return podNamed
	}
}

// kubeRayAction maps the verb of a KubeRay pod event to an action.
func kubeRayAction(verb, _ string) podAction {
	switch verb {
	case "Created":
		return podCreated
	case "Deleted":
		return podDeleted
	default:
		return podNamed
	}
}

// controllerPodMessages are the formats of the controller events that name a pod, from the controllers' sources:
//   - RealPodControl in kubernetes pkg/controller/controller_utils.go, used by the ReplicaSet, ReplicationController,
//     Job and DaemonSet controllers, and its copy in kubeflow training-operator pkg/controller.v1/control/
//     pod_control.go, used for PyTorchJob, TFJob, MPIJob, XGBoostJob, PaddleJob and JAXJob:
//     "Created pod: %v", "Deleted pod: %v", and "Error deleting: %v" with the API error `pods "<name>" ...`.
//     "Error creating: %v" names no pod: the pod was never created, and its error quotes at most the
//     generateName prefix.
//   - StatefulPodControl in kubernetes pkg/controller/statefulset/stateful_pod_control.go:
//     "%s Pod %s in StatefulSet %s successful", "%s Pod %s in StatefulSet %s failed error: %s",
//     "%s Claim %s Pod %s in StatefulSet %s success", "%s Claim %s for Pod %s in StatefulSet %s failed error: %s".
//   - training-operator pkg/controller.v1/common/pod.go: "Pod: %v.%v exited with code %v", namespace and name.
//   - KubeRay ray-operator/controllers/ray/raycluster_controller.go: "Created head Pod %s/%s",
//     "Created worker Pod %s/%s", "Deleted head Pod %s/%s; ...", "Deleted worker Pod %s/%s; ...",
//     "Deleted pod %s/%s", "Deleted Pod %s/%s", "Failed deleting ... Pod %s/%s ...".
//
// A format with a namespace must name the event's own.
var controllerPodMessages = []controllerPodMessage{
	{re: regexp.MustCompile(`^Created pod: ` + podNameRe + `$`), action: always(podCreated)},
	{re: regexp.MustCompile(`^Deleted pod: ` + podNameRe + `$`), action: always(podDeleted)},
	{re: regexp.MustCompile(`^Error deleting: pods "` + podNameRe + `"`), action: always(podNamed)},
	{re: regexp.MustCompile(`^(?P<verb>(?i:create|update|delete)) Pod ` + podNameRe +
		` in StatefulSet \S+ (?P<outcome>successful|failed)`), action: statefulSetAction},
	{re: regexp.MustCompile(`^(?i:create|update|delete) Claim \S+ (?:for )?Pod ` + podNameRe + ` in StatefulSet `),
		action: always(podNamed)},
	{re: regexp.MustCompile(`^Pod: ` + namespaceRe + `\.` + podNameRe + ` exited with code `), action: always(podNamed)},
	{re: regexp.MustCompile(`^(?P<verb>Created|Deleted|Failed deleting) (?:head |worker )?[Pp]od ` + namespaceRe + `/` +
		podNameRe + `(?:$|[;, ])`), action: kubeRayAction},
}

// podInMessage returns the pod a controller event's message names in the event's namespace, and what happened
// to it; podNotNamed when the message has none of the known formats.
func podInMessage(message, namespace string) (string, podAction) {
	for _, m := range controllerPodMessages {
		match := m.re.FindStringSubmatch(message)
		if match == nil {
			continue
		}
		group := func(name string) string {
			if i := m.re.SubexpIndex(name); i > 0 {
				return match[i]
			}
			return ""
		}
		if ns := group("ns"); ns != "" && ns != namespace {
			return "", podNotNamed
		}
		return group("pod"), m.action(group("verb"), group("outcome"))
	}
	return "", podNotNamed
}

// fillControllerPod fills the pod columns of an event on a controller from the pod the event relates to, or
// else from the pod its message names. Columns already set are kept. It returns how the pod uid is still to
// be found, podNotNamed when there is nothing to find.
func fillControllerPod(ce *ContainerEvent, ev *corev1.Event) podAction {
	if ev.InvolvedObject.Kind == "Pod" {
		return podNotNamed
	}
	name, uid, action := "", "", podNotNamed
	if r := ev.Related; r != nil && r.Kind == "Pod" && r.Name != "" && (r.Namespace == "" || r.Namespace == ev.Namespace) {
		name, uid, action = r.Name, string(r.UID), podNamed
	} else {
		name, action = podInMessage(ev.Message, ev.Namespace)
	}
	if action == podNotNamed {
		return podNotNamed
	}
	if ce.PodName == "" {
		ce.PodName = name
	}
	if ce.PodName != name || ce.PodUID != "" {
		return podNotNamed
	}
	if uid != "" {
		ce.PodUID = uid
		return podNotNamed
	}
	if action == podNotCreated {
		return podNotNamed
	}
	return action
}

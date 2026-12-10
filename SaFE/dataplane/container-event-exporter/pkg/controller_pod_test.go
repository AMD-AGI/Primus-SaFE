/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The message samples are the controllers' format strings filled in as they write them.
func TestPodInMessage(t *testing.T) {
	for _, c := range []struct {
		message, namespace string
		pod                string
		action             podAction
	}{
		// RealPodControl: ReplicaSet, ReplicationController, Job, DaemonSet; training-operator's copy.
		{"Created pod: nginx-deployment-7c5ddbdf54-x8f2k", "team", "nginx-deployment-7c5ddbdf54-x8f2k", podCreated},
		{"Deleted pod: nginx-deployment-7c5ddbdf54-x8f2k", "team", "nginx-deployment-7c5ddbdf54-x8f2k", podDeleted},
		{"Created pod: pi-xk2j4", "team", "pi-xk2j4", podCreated},
		{"Created pod: pytorch-simple-master-0", "kubeflow", "pytorch-simple-master-0", podCreated},
		{`Error deleting: pods "nginx-deployment-7c5ddbdf54-x8f2k" is forbidden: User "system:serviceaccount:kube-system:replicaset-controller" cannot delete resource "pods"`,
			"team", "nginx-deployment-7c5ddbdf54-x8f2k", podNamed},
		{`Error creating: pods "nginx-deployment-7c5ddbdf54-" is forbidden: exceeded quota: compute-resources, requested: pods=1, used: pods=10, limited: pods=10`,
			"team", "", podNotNamed},
		{"Created pod: ", "team", "", podNotNamed},
		// StatefulPodControl, title case in current Kubernetes and lower case in older releases.
		{"Create Pod web-0 in StatefulSet web successful", "team", "web-0", podCreated},
		{"create Pod web-0 in StatefulSet web successful", "team", "web-0", podCreated},
		{"Delete Pod web-1 in StatefulSet web successful", "team", "web-1", podDeleted},
		{"Update Pod web-1 in StatefulSet web successful", "team", "web-1", podNamed},
		{`create Pod web-0 in StatefulSet web failed error: pods "web-0" is forbidden: exceeded quota: q`, "team", "web-0", podNotCreated},
		{`Delete Pod web-1 in StatefulSet web failed error: pods "web-1" is forbidden`, "team", "web-1", podNamed},
		{"Create Claim www-web-0 Pod web-0 in StatefulSet web success", "team", "web-0", podNamed},
		{`create Claim www-web-0 for Pod web-0 in StatefulSet web failed error: persistentvolumeclaims "www-web-0" is forbidden`,
			"team", "web-0", podNamed},
		// training-operator's exit event names namespace.name, of the event's namespace only.
		{"Pod: kubeflow.pytorch-simple-worker-0 exited with code 1", "kubeflow", "pytorch-simple-worker-0", podNamed},
		{"Pod: kubeflow.pytorch-simple-worker-0 exited with code 1", "team", "", podNotNamed},
		// KubeRay names namespace/name, of the event's namespace only.
		{"Created head Pod default/raycluster-kuberay-head-x7k2p", "default", "raycluster-kuberay-head-x7k2p", podCreated},
		{"Created worker Pod default/raycluster-kuberay-worker-small-group-5xq7z", "default",
			"raycluster-kuberay-worker-small-group-5xq7z", podCreated},
		{"Deleted head Pod default/raycluster-kuberay-head-x7k2p; Pod status: Failed; Pod restart policy: Never; Ray container terminated status: nil",
			"default", "raycluster-kuberay-head-x7k2p", podDeleted},
		{"Deleted worker Pod default/raycluster-kuberay-worker-small-group-5xq7z for group small-group: scale down", "default",
			"raycluster-kuberay-worker-small-group-5xq7z", podDeleted},
		{"Deleted pod default/raycluster-kuberay-worker-small-group-5xq7z", "default", "raycluster-kuberay-worker-small-group-5xq7z", podDeleted},
		{"Deleted Pod default/raycluster-kuberay-worker-small-group-5xq7z", "default", "raycluster-kuberay-worker-small-group-5xq7z", podDeleted},
		{"Failed deleting worker Pod default/raycluster-kuberay-worker-small-group-5xq7z; Pod status: Running; Pod restart policy: Always; Ray container terminated status: nil, timeout",
			"default", "raycluster-kuberay-worker-small-group-5xq7z", podNamed},
		{"Created worker Pod other/raycluster-kuberay-worker-small-group-5xq7z", "default", "", podNotNamed},
		{"Deleted Pods for RayCluster default/raycluster-kuberay due to suspension", "default", "", podNotNamed},
		// Events that name no pod.
		{"Created job hello-28940820", "team", "", podNotNamed},
		{"Scaled up replica set nginx-deployment-7c5ddbdf54 to 3", "team", "", podNotNamed},
		{"Saw completed job: hello-28940820, condition: Complete", "team", "", podNotNamed},
	} {
		pod, action := podInMessage(c.message, c.namespace)
		if pod != c.pod || action != c.action {
			t.Errorf("podInMessage(%q, %q) = %q, %d; want %q, %d", c.message, c.namespace, pod, action, c.pod, c.action)
		}
	}
}

func controllerEvent(kind, message string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "team", UID: "ev-1"},
		InvolvedObject: corev1.ObjectReference{Kind: kind, Name: "owner", UID: "owner-uid", Namespace: "team"},
		Type:           "Normal", Reason: "SuccessfulCreate", Message: message,
		FirstTimestamp: metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)),
	}
}

func TestFillControllerPodFromTheMessage(t *testing.T) {
	ev := controllerEvent("ReplicaSet", "Created pod: nginx-deployment-7c5ddbdf54-x8f2k")
	ce := toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podCreated {
		t.Errorf("lookup = %d, want podCreated", got)
	}
	if ce.PodName != "nginx-deployment-7c5ddbdf54-x8f2k" || ce.PodUID != "" || ce.InvolvedKind != "ReplicaSet" ||
		ce.InvolvedName != "owner" || ce.ContainerName != "" {
		t.Errorf("columns = %+v", ce)
	}
}

func TestFillControllerPodFromTheRelatedPod(t *testing.T) {
	ev := controllerEvent("LeaderWorkerSet", "Created worker statefulset for leader pod lws-sample-0")
	ev.Related = &corev1.ObjectReference{Kind: "Pod", Namespace: "team", Name: "lws-sample-0", UID: "pod-uid"}
	ce := toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNotNamed {
		t.Errorf("lookup = %d; a related pod's uid needs none", got)
	}
	if ce.PodName != "lws-sample-0" || ce.PodUID != "pod-uid" {
		t.Errorf("columns = %+v", ce)
	}

	// A related pod without a uid is looked up; one of another namespace is not the event's.
	ev.Related.UID = ""
	ce = toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNamed || ce.PodName != "lws-sample-0" || ce.PodUID != "" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}
	ev.Related.Namespace = "other"
	ce = toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}
}

func TestFillControllerPodKeepsWhatIsSet(t *testing.T) {
	// A pod's own event is the kubelet's or the scheduler's, and its columns are the pod's.
	ev := controllerEvent("Pod", "Created pod: other")
	ce := toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "owner" || ce.PodUID != "owner-uid" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}

	ev = controllerEvent("ReplicaSet", "Created pod: nginx-deployment-7c5ddbdf54-x8f2k")
	ce = ContainerEvent{PodName: "set-before"}
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "set-before" || ce.PodUID != "" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}
	ce = ContainerEvent{PodUID: "uid-before"}
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "nginx-deployment-7c5ddbdf54-x8f2k" || ce.PodUID != "uid-before" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}
}

func TestFillControllerPodOfAFailedCreateHasNoUid(t *testing.T) {
	ev := controllerEvent("StatefulSet", `create Pod web-0 in StatefulSet web failed error: pods "web-0" is forbidden`)
	ce := toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "web-0" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}

	ev = controllerEvent("ReplicaSet", `Error creating: pods "nginx-deployment-7c5ddbdf54-" is forbidden: exceeded quota`)
	ce = toContainerEvent(ev, time.Now())
	if got := fillControllerPod(&ce, ev); got != podNotNamed || ce.PodName != "" {
		t.Errorf("lookup = %d, columns = %+v", got, ce)
	}
}

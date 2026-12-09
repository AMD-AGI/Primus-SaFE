/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	t0   = time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	yes  = true
	now  = t0.Add(time.Hour)
	tGPU = "amd.com/gpu"
)

// safePod is a Pod SaFE dispatched for workload train-abc in workspace team-a,
// owned by a PyTorchJob, with the labels of a dispatcher that predates the
// workspace and kind labels.
func safePod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "train-abc-master-0", Namespace: "team-a", UID: "pod-1",
			CreationTimestamp: metav1.NewTime(t0),
			Labels: map[string]string{
				WorkloadIDLabel: "train-abc", WorkloadUIDLabel: "wl-uid-1",
				"primus-safe.workload.dispatch.count": "1", "training.kubeflow.org/replica-type": "master",
			},
			Annotations: map[string]string{UserNameAnnotation: "alice", MainContainerAnnotation: "pytorch"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v1", Kind: "PyTorchJob", Name: "train-abc", UID: "pj-1", Controller: &yes,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{
				{Name: "sidecar", Image: "sidecar:1"},
				{Name: "pytorch", Image: "train:2", Command: []string{"bash", "-c"}, Args: []string{"python train.py"},
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"amd.com/gpu": resource.MustParse("8")}}},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "192.0.2.7",
			StartTime: &metav1.Time{Time: t0.Add(time.Minute)},
		},
	}
}

func pytorchChain() Chain {
	return Chain{Resolved: true, Owners: []Owner{{
		APIVersion: "kubeflow.org/v1", Kind: "PyTorchJob", Name: "train-abc", UID: "pj-1",
		Labels: map[string]string{WorkloadIDLabel: "train-abc", WorkloadUIDLabel: "wl-uid-1", "owner": "label"},
	}}}
}

func TestDeriveTakesWorkspaceAndKindFromTheNewLabels(t *testing.T) {
	pod := safePod()
	pod.Labels[WorkspaceIDLabel] = "ws-a"
	pod.Labels[WorkloadKindLabel] = "UnifiedJob"
	d := Derive(pod, pytorchChain(), tGPU, now)
	want := Workload{UID: "wl-uid-1", Name: "train-abc", Workspace: "ws-a", Kind: "UnifiedJob", User: "alice"}
	if d.Workload != want {
		t.Errorf("workload = %+v, want %+v", d.Workload, want)
	}
	if d.Instance.Kind != "PyTorchJob" {
		t.Errorf("instance kind = %q, want the top owner's kind", d.Instance.Kind)
	}
}

// A Pod running today carries neither label: the workspace is its namespace,
// the kind the top of its owner chain.
func TestDeriveFallsBackForPodsWithoutTheNewLabels(t *testing.T) {
	pod := safePod()
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5d9", UID: "rs-1", Controller: &yes}}
	chain := Chain{Resolved: true, Owners: []Owner{
		{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5d9", UID: "rs-1", Labels: map[string]string{}},
		{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "dep-1", Labels: map[string]string{WorkloadIDLabel: "web"}},
	}}
	d := Derive(pod, chain, tGPU, now)
	if d.Workload.Workspace != "team-a" || d.Workload.Kind != "Deployment" {
		t.Errorf("workload = %+v, want workspace team-a and kind Deployment", d.Workload)
	}
	if d.Instance.Kind != "Deployment" || d.Instance.ParentID != "rs-1" {
		t.Errorf("instance kind %q parent %q", d.Instance.Kind, d.Instance.ParentID)
	}
	// The labels are the top owner's, with the Pod's workload uid where it lacks one.
	if d.Instance.Labels[WorkloadIDLabel] != "web" || d.Instance.Labels[WorkloadUIDLabel] != "wl-uid-1" {
		t.Errorf("instance labels = %v", d.Instance.Labels)
	}
}

// An owner chain that could not be read gives the kind of the highest owner
// reference known: the direct controller owner when nothing could be read.
func TestDeriveKindOfAnUnresolvedChain(t *testing.T) {
	pod := safePod()
	direct := Chain{Owners: []Owner{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5d9", UID: "rs-1"}}}
	if got := Derive(pod, direct, tGPU, now).Workload.Kind; got != "ReplicaSet" {
		t.Errorf("kind = %q, want the direct controller owner's", got)
	}
	partial := Chain{Owners: []Owner{
		{Kind: "ReplicaSet", UID: "rs-1", Labels: map[string]string{}},
		{Kind: "Deployment", UID: "dep-1"},
	}}
	d := Derive(pod, partial, tGPU, now)
	if d.Workload.Kind != "Deployment" {
		t.Errorf("kind = %q, want Deployment, named by the ReplicaSet", d.Workload.Kind)
	}
	// Without the top owner's labels the instance keeps the Pod's.
	if d.Instance.Labels["training.kubeflow.org/replica-type"] != "master" {
		t.Errorf("instance labels = %v, want the Pod's", d.Instance.Labels)
	}
	bare := safePod()
	bare.OwnerReferences = nil
	if d := Derive(bare, Chain{Resolved: true}, tGPU, now); d.Workload.Kind != "Pod" || d.Instance.Kind != "Pod" || d.Instance.ParentID != "" {
		t.Errorf("bare Pod = %+v / %+v", d.Workload, d.Instance)
	}
}

func TestDeriveInstanceOfARunningPod(t *testing.T) {
	d := Derive(safePod(), pytorchChain(), tGPU, now)
	in := d.Instance
	start := t0.Add(time.Minute)
	want := Instance{
		UID: "pod-1", Name: "train-abc-master-0", Namespace: "team-a", Kind: "PyTorchJob", ParentID: "pj-1",
		User: "alice", Image: "train:2", Command: "bash -c python train.py", State: "RUNNING", Node: "node-a",
		IP: "192.0.2.7", GPUs: 8, CreatedAt: t0, StartTime: &start,
		Labels:      map[string]string{WorkloadIDLabel: "train-abc", WorkloadUIDLabel: "wl-uid-1", "owner": "label"},
		Annotations: nil,
	}
	if !reflect.DeepEqual(in, want) {
		t.Errorf("instance = %+v\nwant       %+v", in, want)
	}
	if !in.Live() {
		t.Error("a running Pod is not live")
	}
}

func TestDeriveInstanceOfATerminalPod(t *testing.T) {
	finished := t0.Add(2 * time.Hour)
	pod := safePod()
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.NewTime(finished.Add(time.Minute))}}},
		{Name: "pytorch", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, FinishedAt: metav1.NewTime(finished)}}},
	}
	in := Derive(pod, pytorchChain(), tGPU, now).Instance
	if in.State != "FAILED" || in.Live() || in.ExitCode == nil || *in.ExitCode != 137 || in.EndTime == nil || !in.EndTime.Equal(finished) {
		t.Errorf("state %s exit %v end %v; want FAILED, the main container's 137 and its finish", in.State, in.ExitCode, in.EndTime)
	}

	// A terminal Pod whose containers do not tell when it ended still gets an end.
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses = nil
	in = Derive(pod, pytorchChain(), tGPU, now).Instance
	if in.State != "COMPLETED" || in.EndTime == nil || !in.EndTime.Equal(now) || in.ExitCode != nil {
		t.Errorf("state %s end %v exit %v", in.State, in.EndTime, in.ExitCode)
	}
	deleted := metav1.NewTime(t0.Add(3 * time.Hour))
	pod.DeletionTimestamp = &deleted
	if in := Derive(pod, pytorchChain(), tGPU, now).Instance; !in.EndTime.Equal(deleted.Time) {
		t.Errorf("end %v, want the deletion time", in.EndTime)
	}

	pod.Status.Phase = corev1.PodPending
	if in := Derive(pod, pytorchChain(), tGPU, now).Instance; in.State != "PENDING" || !in.Live() || in.EndTime != nil {
		t.Errorf("pending Pod = %+v", in)
	}
}

func TestPodGPUCountPrefersLimits(t *testing.T) {
	pod := safePod()
	pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}
	pod.Spec.Containers[1].Resources.Requests = corev1.ResourceList{"amd.com/gpu": resource.MustParse("4")}
	if got := podGPUCount(pod, tGPU); got != 10 {
		t.Errorf("gpus = %d, want 8 limited plus 2 requested", got)
	}
	if got := podGPUCount(pod, "nvidia.com/gpu"); got != 0 {
		t.Errorf("gpus of another resource = %d", got)
	}
}

// A workload that is its own root is indexed as the Pod tells it, whatever the
// stored row says (SaFE's push writes kind Workload there); every owner is an
// ancestor.
func TestInfoOfARootWorkloadIsThePods(t *testing.T) {
	d := Derive(safePod(), pytorchChain(), tGPU, now)
	info := d.Info([]AncestorRow{{UID: "wl-uid-1", Name: "stale", Kind: "Workload"}})
	if info.WorkloadUID != "wl-uid-1" || info.WorkloadName != "train-abc" || info.Type != "PyTorchJob" ||
		info.Namespace != "team-a" || info.User != "alice" || info.InfraType != "kubernetes" {
		t.Errorf("info = %+v", info)
	}
	if !reflect.DeepEqual(info.AncestorUIDs, []string{"pj-1"}) {
		t.Errorf("ancestors = %v", info.AncestorUIDs)
	}
	if got := d.Info(nil); !reflect.DeepEqual(got, info) {
		t.Errorf("without the stored chain = %+v, want %+v", got, info)
	}
}

// A workload with a stored parent is attributed to the root of its chain, with
// itself, every parent between and every owner as an ancestor.
func TestInfoOfAChildWorkloadIsItsRoots(t *testing.T) {
	d := Derive(safePod(), pytorchChain(), tGPU, now)
	info := d.Info([]AncestorRow{
		{UID: "wl-uid-1", Name: "train-abc"},
		{UID: "mid-1", Name: "mid"},
		{UID: "root-1", Name: "campaign", Namespace: "team-a", User: "bob", Kind: "Workload"},
	})
	if info.WorkloadUID != "root-1" || info.WorkloadName != "campaign" || info.User != "bob" || info.Type != "Workload" {
		t.Errorf("info = %+v", info)
	}
	if !reflect.DeepEqual(info.AncestorUIDs, []string{"pj-1", "wl-uid-1", "mid-1"}) {
		t.Errorf("ancestors = %v", info.AncestorUIDs)
	}
}

// Without a SaFE workload row the top owner is the root, as workload-manager
// records it.
func TestInfoWithoutAWorkloadUID(t *testing.T) {
	pod := safePod()
	delete(pod.Labels, WorkloadUIDLabel)
	chain := Chain{Resolved: true, Owners: []Owner{{Kind: "ReplicaSet", UID: "rs-1"}, {Kind: "Deployment", UID: "dep-1"}}}
	info := Derive(pod, chain, tGPU, now).Info(nil)
	if info.WorkloadUID != "dep-1" || info.WorkloadName != "train-abc" || !reflect.DeepEqual(info.AncestorUIDs, []string{"rs-1"}) {
		t.Errorf("info = %+v", info)
	}
	pod.OwnerReferences = nil
	if info := Derive(pod, Chain{Resolved: true}, tGPU, now).Info(nil); info.WorkloadUID != "pod-1" {
		t.Errorf("bare Pod info = %+v", info)
	}
}

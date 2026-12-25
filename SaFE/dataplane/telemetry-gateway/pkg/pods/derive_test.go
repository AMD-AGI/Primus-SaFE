/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"encoding/json"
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
	// The labels are the top owner's, with the Pod's own workload id and uid.
	if want := map[string]string{WorkloadIDLabel: "train-abc", WorkloadUIDLabel: "wl-uid-1"}; !reflect.DeepEqual(d.Instance.Labels, want) {
		t.Errorf("instance labels = %v, want %v", d.Instance.Labels, want)
	}
}

// The identity on the instance is one workload's: the Pod's, completed by the
// top owner's only when that is the same workload.
func TestWithIdentityLabelsNeverMixesTwoWorkloads(t *testing.T) {
	ids := func(id, uid, workspace string) map[string]string {
		out := map[string]string{}
		for k, v := range map[string]string{WorkloadIDLabel: id, WorkloadUIDLabel: uid, WorkspaceIDLabel: workspace} {
			if v != "" {
				out[k] = v
			}
		}
		return out
	}
	for name, tc := range map[string]struct{ owner, pod, want map[string]string }{
		"the owner has none":                {ids("", "", ""), ids("a", "ua", "ws-a"), ids("a", "ua", "ws-a")},
		"the Pod has none":                  {ids("a", "ua", "ws-a"), ids("", "", ""), ids("a", "ua", "ws-a")},
		"the same workload":                 {ids("a", "ua", "ws-a"), ids("a", "", ""), ids("a", "ua", "ws-a")},
		"another workload":                  {ids("b", "ub", "ws-b"), ids("a", "ua", "ws-a"), ids("a", "ua", "ws-a")},
		"another workload, a Pod by its id": {ids("b", "ub", "ws-b"), ids("a", "", ""), ids("a", "", "")},
	} {
		if got := withIdentityLabels(tc.owner, tc.pod); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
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
		Containers:  []Container{{Name: "sidecar", Image: "sidecar:1"}, {Name: "pytorch", Image: "train:2"}},
		Status:      &PodStatus{Role: "master"},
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

// Each container of the spec is recorded with its state now and, once it has
// restarted, how its previous run ended (lastState.terminated); a container the
// kubelet has not reported yet has its name and image only.
func TestDeriveRecordsEachContainersStateAndLastTermination(t *testing.T) {
	pod := safePod()
	started, prevStart, prevEnd := t0.Add(30*time.Minute), t0.Add(2*time.Minute), t0.Add(29*time.Minute)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "pytorch", Image: "registry.example/train@sha256:1", RestartCount: 2,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 137, Signal: 9, Reason: "OOMKilled", Message: "not kept",
			StartedAt: metav1.NewTime(prevStart), FinishedAt: metav1.NewTime(prevEnd),
		}},
	}}
	nine := int32(9)
	want := []Container{
		{Name: "sidecar", Image: "sidecar:1"},
		{Name: "pytorch", Image: "train:2", RestartCount: 2,
			Current:         &ContainerState{State: ContainerRunning, StartedAt: &started},
			LastTermination: &Termination{ExitCode: 137, Signal: &nine, Reason: "OOMKilled", StartedAt: &prevStart, FinishedAt: &prevEnd}},
	}
	if got := Derive(pod, pytorchChain(), tGPU, now).Instance.Containers; !reflect.DeepEqual(got, want) {
		t.Errorf("containers = %s\nwant         %s", mustJSON(t, got), mustJSON(t, want))
	}

	// Waiting and terminated states; an exit code of 0 is kept, a signal of 0 is none.
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 0, Reason: "Completed", StartedAt: metav1.NewTime(prevStart), FinishedAt: metav1.NewTime(prevEnd)}}},
		{Name: "pytorch", RestartCount: 3, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "CrashLoopBackOff", Message: "back-off 40s restarting failed container"}}},
	}
	zero := int32(0)
	got := Derive(pod, pytorchChain(), tGPU, now).Instance.Containers
	if want := (&ContainerState{State: ContainerTerminated, Reason: "Completed", ExitCode: &zero, StartedAt: &prevStart, FinishedAt: &prevEnd}); !reflect.DeepEqual(got[0].Current, want) {
		t.Errorf("sidecar = %s", mustJSON(t, got[0]))
	}
	if want := (&ContainerState{State: ContainerWaiting, Reason: "CrashLoopBackOff", Message: "back-off 40s restarting failed container"}); !reflect.DeepEqual(got[1].Current, want) ||
		got[1].LastTermination != nil || got[1].RestartCount != 3 {
		t.Errorf("pytorch = %s", mustJSON(t, got[1]))
	}
	if b := string(mustJSON(t, got[0])); b != `{"name":"sidecar","image":"sidecar:1","current":{"state":"terminated","reason":"Completed","exit_code":0,"started_at":"2026-12-09T08:02:00Z","finished_at":"2026-12-09T08:29:00Z"}}` {
		t.Errorf("stored as %s", b)
	}
}

// The Pod's own reason and message, its DisruptionTarget condition and when its deletion was
// requested (the deletion timestamp less the grace period) are recorded with its phase then; a
// Pod that says none of them has no status, and other conditions are not recorded.
func TestDeriveRecordsThePodsStatus(t *testing.T) {
	pod := safePod()
	delete(pod.Labels, "training.kubeflow.org/replica-type")
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if s := Derive(pod, pytorchChain(), tGPU, now).Instance.Status; s != nil {
		t.Errorf("status of a Pod that says nothing = %s", mustJSON(t, s))
	}

	evicted, deletion := t0.Add(20*time.Minute), t0.Add(21*time.Minute)
	grace := int64(30)
	pod.Status.Phase, pod.Status.Reason, pod.Status.Message = corev1.PodFailed, "Evicted", "The node was low on resource: memory."
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
		Reason: "TerminationByKubelet", Message: "The node was low on resource: memory.", LastTransitionTime: metav1.NewTime(evicted)})
	pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &metav1.Time{Time: deletion.Add(30 * time.Second)}, &grace
	got := Derive(pod, pytorchChain(), tGPU, now).Instance.Status
	want := &PodStatus{Reason: "Evicted", Message: "The node was low on resource: memory.",
		DisruptionTarget: &PodCondition{Type: "DisruptionTarget", Status: "True", Reason: "TerminationByKubelet",
			Message: "The node was low on resource: memory.", LastTransitionTime: &evicted},
		Deletion: &Deletion{RequestedAt: deletion, Phase: "Failed"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("status = %s\nwant     %s", mustJSON(t, got), mustJSON(t, want))
	}
	if b := string(mustJSON(t, got)); b != `{"reason":"Evicted","message":"The node was low on resource: memory.",`+
		`"disruption_target":{"type":"DisruptionTarget","status":"True","reason":"TerminationByKubelet","message":"The node was low on resource: memory.","last_transition_time":"2026-12-09T08:20:00Z"},`+
		`"deletion":{"requested_at":"2026-12-09T08:21:00Z","phase":"Failed"}}` {
		t.Errorf("stored as %s", b)
	}

	// A deletion without a grace period is requested at its timestamp.
	pod = safePod()
	pod.DeletionTimestamp = &metav1.Time{Time: deletion}
	if s := Derive(pod, pytorchChain(), tGPU, now).Instance.Status; s == nil || s.Deletion == nil ||
		!s.Deletion.RequestedAt.Equal(deletion) || s.Deletion.Phase != "Running" || s.DisruptionTarget != nil {
		t.Errorf("status = %s", mustJSON(t, s))
	}
}

// The PodScheduled condition, the replica type and index of each job controller, the first start of
// a container and the reason the Pod waits for now are recorded.
func TestDeriveRecordsSchedulingRoleAndWaiting(t *testing.T) {
	scheduledAt, firstRun := t0.Add(5*time.Second), t0.Add(4*time.Minute)
	pod := safePod()
	pod.Labels["training.kubeflow.org/replica-type"] = "Worker"
	pod.Labels["training.kubeflow.org/replica-index"] = "3"
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(scheduledAt)}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "pull access denied"}}}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(firstRun.Add(time.Minute))}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: metav1.NewTime(firstRun)}}},
		{Name: "pytorch", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}},
	}
	in := Derive(pod, pytorchChain(), tGPU, now).Instance
	three := 3
	want := &PodStatus{Scheduled: &Scheduled{Reason: "Scheduled", Time: &scheduledAt}, Role: "worker", ReplicaIndex: &three,
		FirstRunningAt: &firstRun, Waiting: []Waiting{{Reason: "Init:ErrImagePull", Message: "pull access denied", Since: now}}}
	if !reflect.DeepEqual(in.Status, want) {
		t.Errorf("status = %s\nwant     %s", mustJSON(t, in.Status), mustJSON(t, want))
	}
	if in.Waiting == nil || in.Waiting.Reason != "Init:ErrImagePull" {
		t.Errorf("waiting now = %+v", in.Waiting)
	}

	// Unschedulable wins, at the condition's transition; then the main container over another.
	unsched := t0.Add(time.Minute)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/12 nodes are available", LastTransitionTime: metav1.NewTime(unsched)}}
	if w := Derive(pod, pytorchChain(), tGPU, now).Instance.Waiting; w == nil || *w != (Waiting{Reason: "Unschedulable", Message: "0/12 nodes are available", Since: unsched}) {
		t.Errorf("unschedulable waiting = %+v", w)
	}
	if s := Derive(pod, pytorchChain(), tGPU, now).Instance.Status.Scheduled; s == nil || s.Reason != "Unschedulable" {
		t.Errorf("scheduled = %+v", s)
	}
	pod.Status.Conditions, pod.Status.InitContainerStatuses = nil, nil
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}},
		{Name: "pytorch", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
	}
	if w := Derive(pod, pytorchChain(), tGPU, now).Instance.Waiting; w == nil || w.Reason != "ImagePullBackOff" {
		t.Errorf("waiting = %+v, want the main container's", w)
	}
	pod.Status.ContainerStatuses = pod.Status.ContainerStatuses[:1]
	if w := Derive(pod, pytorchChain(), tGPU, now).Instance.Waiting; w == nil || w.Reason != "ContainerCreating" {
		t.Errorf("waiting = %+v, want the other container's", w)
	}
	pod.Status.ContainerStatuses = nil
	if w := Derive(pod, pytorchChain(), tGPU, now).Instance.Waiting; w != nil {
		t.Errorf("waiting of a Pod that waits for nothing = %+v", w)
	}
}

func TestPodRoleOfEachController(t *testing.T) {
	cases := []struct {
		labels map[string]string
		role   string
		index  int
	}{
		{map[string]string{"training.kubeflow.org/replica-type": "Master", "training.kubeflow.org/replica-index": "0"}, "master", 0},
		{map[string]string{"training.kubeflow.org/replica-type": "worker"}, "worker", -1},
		{map[string]string{"leaderworkerset.sigs.k8s.io/worker-index": "0"}, "leader", 0},
		{map[string]string{"leaderworkerset.sigs.k8s.io/worker-index": "2"}, "worker", 2},
		{map[string]string{"leaderworkerset.sigs.k8s.io/worker-index": "x"}, "worker", -1},
		{map[string]string{"ray.io/node-type": "head"}, "head", -1},
		{map[string]string{"batch.kubernetes.io/job-completion-index": "5"}, "", 5},
		{map[string]string{"apps.kubernetes.io/pod-index": "1"}, "", 1},
		{map[string]string{"apps.kubernetes.io/pod-index": "-1"}, "", -1},
		{nil, "", -1},
	}
	for _, c := range cases {
		role, index := podRole(c.labels)
		got := -1
		if index != nil {
			got = *index
		}
		if role != c.role || got != c.index {
			t.Errorf("%v: role %q index %d, want %q %d", c.labels, role, got, c.role, c.index)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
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
		info.Namespace != "team-a" || info.User != "alice" || info.InfraType != "kubernetes" ||
		info.WorkloadID != "train-abc" || info.Workspace != "team-a" {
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
	// The SaFE id and workspace stay the Pod's own workload's, not the root's.
	if info.WorkloadUID != "root-1" || info.WorkloadName != "campaign" || info.User != "bob" || info.Type != "Workload" ||
		info.WorkloadID != "train-abc" || info.Workspace != "team-a" {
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

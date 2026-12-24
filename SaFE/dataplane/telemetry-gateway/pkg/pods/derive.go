/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package pods builds the workload association from the Pods SaFE dispatches:
// a Pod informer writes each Pod's workload, its owner chain and the Pod itself
// into workload, workload_instances and workload_instance_reference, and keeps
// the workload cache's pod index up to date as the events arrive.
package pods

import (
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
)

// The labels and annotations SaFE's dispatcher puts on the Pods it creates.
const (
	WorkloadIDLabel  = "primus-safe.workload.id"
	WorkloadUIDLabel = "primus-safe.workload.uid"
	// WorkspaceIDLabel and WorkloadKindLabel are only on Pods of objects
	// created since the dispatcher added them; older Pods fall back to the
	// namespace and the owner chain.
	WorkspaceIDLabel        = "primus-safe.workspace.id"
	WorkloadKindLabel       = "primus-safe.workload.kind"
	UserNameAnnotation      = "primus-safe.user.name"
	MainContainerAnnotation = "primus-safe.main.container"

	infraKubernetes = "kubernetes"
	podKind         = "Pod"
)

// Owner is one object of a Pod's owner chain. Labels and Annotations are nil
// when the object could not be read.
type Owner struct {
	APIVersion  string
	Kind        string
	Name        string
	UID         string
	Labels      map[string]string
	Annotations map[string]string
}

// Chain is a Pod's owner chain, the immediate owner first. Resolved is set
// when the walk reached an object without an owner.
type Chain struct {
	Owners   []Owner
	Resolved bool
}

// TopKind is the kind of the highest owner the walk reached: the top of the
// chain when it is resolved, the highest owner reference known otherwise, and
// so the direct controller owner when nothing above it could be read. Empty
// for a Pod without an owner.
func (c Chain) TopKind() string {
	if len(c.Owners) == 0 {
		return ""
	}
	return c.Owners[len(c.Owners)-1].Kind
}

// Workload is the SaFE workload of a Pod as the Pod tells it.
type Workload struct {
	// UID is the Workload's uid (primus-safe.workload.uid). Empty when the Pod
	// carries only the name, which is then looked up.
	UID string
	// Name is primus-safe.workload.id, the Workload's name.
	Name string
	// Workspace is primus-safe.workspace.id, or the Pod's namespace, which is
	// named after the workspace.
	Workspace string
	// Kind is primus-safe.workload.kind, or the kind of the top of the owner chain.
	Kind string
	User string
}

// Instance is the workload_instances row of a Pod.
type Instance struct {
	UID       string
	Name      string
	Namespace string
	// Kind is the kind of the top of the owner chain, "Pod" for a bare Pod.
	Kind string
	// ParentID is the immediate owner's uid.
	ParentID    string
	User        string
	Image       string
	Command     string
	State       string
	Node        string
	IP          string
	GPUs        int
	CreatedAt   time.Time
	StartTime   *time.Time
	EndTime     *time.Time
	ExitCode    *int32
	Labels      map[string]string
	Annotations map[string]string
	// Containers is every container of the Pod spec, in spec order.
	Containers []Container
	// Status is what the Pod itself says of how it is ending; nil when it says nothing.
	Status *PodStatus
	// Waiting is what the Pod waits for now, nil when it waits for nothing; the store adds it to
	// the reasons recorded in pod_status.waiting.
	Waiting *Waiting
}

// PodStatus is the Pod's own part of workload_instances.pod_status: its status.reason and
// status.message (Evicted, DeadlineExceeded, ...), its DisruptionTarget condition, its deletion,
// its scheduling, its role in its job, when a container first ran, and the reasons it waited for.
// A field Kubernetes does not report is left out, so the stored value is kept (see
// upsertInstanceSQL).
type PodStatus struct {
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// DisruptionTarget is the condition the control plane sets on a Pod it is about to terminate:
	// preemption, eviction, taint eviction, Pod garbage collection, kubelet termination.
	DisruptionTarget *PodCondition `json:"disruption_target,omitempty"`
	// Deletion is set once the Pod's deletion is requested; the first one recorded is kept.
	Deletion *Deletion `json:"deletion,omitempty"`
	// Scheduled is the PodScheduled condition: Scheduled once a node took the Pod, else why not.
	Scheduled *Scheduled `json:"scheduled,omitempty"`
	// Role and ReplicaIndex are the Pod's replica type and index in its job, from its labels.
	Role         string `json:"role,omitempty"`
	ReplicaIndex *int   `json:"replica_index,omitempty"`
	// FirstRunningAt is the earliest start of a container of the Pod (the kubelet's clock); the
	// first one recorded is kept.
	FirstRunningAt *time.Time `json:"first_running_at,omitempty"`
	// Waiting holds each reason the Pod waited for, with when it was first seen; only a new row
	// gets it from here, the store adds to a stored one.
	Waiting []Waiting `json:"waiting,omitempty"`
}

// Scheduled is the PodScheduled condition of a Pod.
type Scheduled struct {
	Reason  string     `json:"reason"`
	Message string     `json:"message,omitempty"`
	Time    *time.Time `json:"time,omitempty"`
}

// Waiting is one reason a Pod waited for: it was unschedulable, or a container waited (an init
// container's reason prefixed Init:, as kubectl shows it). Since is when it was first seen:
// the condition's transition for Unschedulable, the informer's clock for a container.
type Waiting struct {
	Reason  string    `json:"reason"`
	Message string    `json:"message,omitempty"`
	Since   time.Time `json:"since"`
}

// PodCondition is one condition of a Pod.
type PodCondition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
	LastTransitionTime *time.Time `json:"last_transition_time,omitempty"`
}

// Deletion is when a Pod's deletion was requested (the control plane's clock: metadata.deletionTimestamp
// less the grace period) and the Pod's phase then, which tells a Pod deleted while it ran from one
// deleted after it ended.
type Deletion struct {
	RequestedAt time.Time `json:"requested_at"`
	Phase       string    `json:"phase,omitempty"`
}

// Container is one container of a Pod as workload_instances.containers keeps it. A field
// Kubernetes does not report is left out, so the stored value is kept (see upsertInstanceSQL).
type Container struct {
	Name         string `json:"name"`
	Image        string `json:"image,omitempty"`
	RestartCount int32  `json:"restart_count,omitempty"`
	// Current is the container's state now; nil before the kubelet reports it.
	Current *ContainerState `json:"current,omitempty"`
	// LastTermination is how the previous run of a restarted container ended.
	LastTermination *Termination `json:"last_termination,omitempty"`
}

// ContainerState is a container's state: waiting (Reason and Message), running (StartedAt) or
// terminated (all but Reason may be set).
type ContainerState struct {
	State      string     `json:"state"`
	Reason     string     `json:"reason,omitempty"`
	Message    string     `json:"message,omitempty"`
	ExitCode   *int32     `json:"exit_code,omitempty"`
	Signal     *int32     `json:"signal,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Termination is how a container run ended. Signal is set only when the kubelet reports one.
type Termination struct {
	ExitCode   int32      `json:"exit_code"`
	Signal     *int32     `json:"signal,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Container states.
const (
	ContainerWaiting    = "waiting"
	ContainerRunning    = "running"
	ContainerTerminated = "terminated"
)

// Live reports whether the instance holds its node: running or pending.
func (i Instance) Live() bool {
	return i.State == "RUNNING" || i.State == "PENDING"
}

// Derived is everything a Pod is recorded as.
type Derived struct {
	Workload Workload
	// Owners is the owner chain, immediate owner first.
	Owners   []Owner
	Instance Instance
}

// Derive tells a Pod's workload, owner chain and instance. now stamps the end
// of a terminal Pod whose containers do not tell it.
func Derive(pod *corev1.Pod, chain Chain, gpuResource string, now time.Time) Derived {
	wl := Workload{
		UID:       pod.Labels[WorkloadUIDLabel],
		Name:      pod.Labels[WorkloadIDLabel],
		Workspace: pod.Labels[WorkspaceIDLabel],
		Kind:      pod.Labels[WorkloadKindLabel],
		User:      pod.Annotations[UserNameAnnotation],
	}
	if wl.Workspace == "" {
		wl.Workspace = pod.Namespace
	}
	topKind := chain.TopKind()
	if wl.Kind == "" {
		wl.Kind = topKind
	}
	if wl.Kind == "" {
		wl.Kind = podKind
	}

	inst := Instance{
		UID:       string(pod.UID),
		Name:      pod.Name,
		Namespace: pod.Namespace,
		Kind:      topKind,
		User:      wl.User,
		State:     podState(pod.Status.Phase),
		Node:      pod.Spec.NodeName,
		IP:        podIP(pod),
		GPUs:      podGPUCount(pod, gpuResource),
		CreatedAt: pod.CreationTimestamp.Time,
	}
	if inst.Kind == "" {
		inst.Kind = podKind
	}
	if len(chain.Owners) > 0 {
		inst.ParentID = chain.Owners[0].UID
	}
	if c := mainContainer(pod); c != nil {
		inst.Image = c.Image
		inst.Command = strings.TrimSpace(strings.Join(append(append([]string{}, c.Command...), c.Args...), " "))
	}
	if pod.Status.StartTime != nil {
		t := pod.Status.StartTime.Time
		inst.StartTime = &t
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		inst.EndTime, inst.ExitCode = podEnd(pod, now)
	}
	inst.Labels, inst.Annotations = pod.Labels, pod.Annotations
	if n := len(chain.Owners); n > 0 && chain.Owners[n-1].Labels != nil {
		inst.Labels, inst.Annotations = chain.Owners[n-1].Labels, chain.Owners[n-1].Annotations
	}
	inst.Labels = withIdentityLabels(inst.Labels, pod.Labels)
	inst.Containers = podContainers(pod)
	inst.Waiting = podWaiting(pod, now)
	inst.Status = podStatus(pod, inst.Waiting)

	return Derived{Workload: wl, Owners: chain.Owners, Instance: inst}
}

// podStatus is the Pod's reason, message, DisruptionTarget condition, deletion, scheduling, role,
// first container start and the reason it waits for now, nil when it has none of them.
func podStatus(pod *corev1.Pod, waiting *Waiting) *PodStatus {
	s := PodStatus{Reason: pod.Status.Reason, Message: pod.Status.Message}
	for _, c := range pod.Status.Conditions {
		switch c.Type {
		case corev1.DisruptionTarget:
			s.DisruptionTarget = &PodCondition{Type: string(c.Type), Status: string(c.Status), Reason: c.Reason,
				Message: c.Message, LastTransitionTime: timePtr(c.LastTransitionTime)}
		case corev1.PodScheduled:
			s.Scheduled = &Scheduled{Reason: c.Reason, Message: c.Message, Time: timePtr(c.LastTransitionTime)}
			if c.Status == corev1.ConditionTrue && c.Reason == "" {
				s.Scheduled.Reason = "Scheduled"
			}
		}
	}
	if t := deletionRequestedAt(pod); t != nil {
		s.Deletion = &Deletion{RequestedAt: *t, Phase: string(pod.Status.Phase)}
	}
	s.Role, s.ReplicaIndex = podRole(pod.Labels)
	s.FirstRunningAt = firstRunningAt(pod)
	if waiting != nil {
		s.Waiting = []Waiting{*waiting}
	}
	if s.Reason == "" && s.Message == "" && s.DisruptionTarget == nil && s.Deletion == nil && s.Scheduled == nil &&
		s.Role == "" && s.ReplicaIndex == nil && s.FirstRunningAt == nil && s.Waiting == nil {
		return nil
	}
	return &s
}

// The labels the job controllers put on their Pods: the replica type and index of training-operator,
// the worker index of a LeaderWorkerSet (0 is the leader), the node type of KubeRay, the completion
// index of an indexed Job and the ordinal of a StatefulSet Pod.
const (
	kubeflowReplicaTypeLabel  = "training.kubeflow.org/replica-type"
	kubeflowReplicaIndexLabel = "training.kubeflow.org/replica-index"
	lwsWorkerIndexLabel       = "leaderworkerset.sigs.k8s.io/worker-index"
	rayNodeTypeLabel          = "ray.io/node-type"
	jobCompletionIndexLabel   = "batch.kubernetes.io/job-completion-index"
	statefulSetPodIndexLabel  = "apps.kubernetes.io/pod-index"
)

// podRole is the Pod's role and replica index in its job, from the labels of its controller.
func podRole(labels map[string]string) (string, *int) {
	index := func(key string) *int {
		if n, err := strconv.Atoi(labels[key]); err == nil && n >= 0 {
			return &n
		}
		return nil
	}
	switch {
	case labels[kubeflowReplicaTypeLabel] != "":
		return strings.ToLower(labels[kubeflowReplicaTypeLabel]), index(kubeflowReplicaIndexLabel)
	case labels[lwsWorkerIndexLabel] != "":
		i := index(lwsWorkerIndexLabel)
		if i != nil && *i == 0 {
			return "leader", i
		}
		return "worker", i
	case labels[rayNodeTypeLabel] != "":
		return labels[rayNodeTypeLabel], nil
	case labels[jobCompletionIndexLabel] != "":
		return "", index(jobCompletionIndexLabel)
	case labels[statefulSetPodIndexLabel] != "":
		return "", index(statefulSetPodIndexLabel)
	}
	return "", nil
}

// firstRunningAt is the earliest start a container of the Pod reports, its current run's or its
// previous one's; nil before one ran.
func firstRunningAt(pod *corev1.Pod) *time.Time {
	var first *time.Time
	consider := func(t metav1.Time) {
		if !t.IsZero() && (first == nil || t.Time.Before(*first)) {
			first = timePtr(t)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Running != nil {
			consider(cs.State.Running.StartedAt)
		}
		if cs.State.Terminated != nil {
			consider(cs.State.Terminated.StartedAt)
		}
		if cs.LastTerminationState.Terminated != nil {
			consider(cs.LastTerminationState.Terminated.StartedAt)
		}
	}
	return first
}

// podWaiting is the first reason the Pod waits for now: unschedulable, else an init container's,
// else the main container's, else another container's; nil when it waits for none.
func podWaiting(pod *corev1.Pod, now time.Time) *Waiting {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason != "" {
			since := now.UTC()
			if t := timePtr(c.LastTransitionTime); t != nil {
				since = *t
			}
			return &Waiting{Reason: c.Reason, Message: c.Message, Since: since}
		}
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return &Waiting{Reason: "Init:" + w.Reason, Message: w.Message, Since: now.UTC()}
		}
	}
	mainName := ""
	if c := mainContainer(pod); c != nil {
		mainName = c.Name
	}
	var other *Waiting
	for _, cs := range pod.Status.ContainerStatuses {
		w := cs.State.Waiting
		if w == nil || w.Reason == "" {
			continue
		}
		entry := &Waiting{Reason: w.Reason, Message: w.Message, Since: now.UTC()}
		if cs.Name == mainName {
			return entry
		}
		if other == nil {
			other = entry
		}
	}
	return other
}

// deletionRequestedAt is when the Pod's deletion was requested: metadata.deletionTimestamp is that
// moment plus the grace period.
func deletionRequestedAt(pod *corev1.Pod) *time.Time {
	if pod.DeletionTimestamp == nil || pod.DeletionTimestamp.IsZero() {
		return nil
	}
	t := pod.DeletionTimestamp.Time
	if pod.DeletionGracePeriodSeconds != nil {
		t = t.Add(-time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second)
	}
	t = t.UTC()
	return &t
}

// podContainers is every container of the Pod spec with its reported status, in spec order.
func podContainers(pod *corev1.Pod) []Container {
	statuses := make(map[string]*corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		statuses[pod.Status.ContainerStatuses[i].Name] = &pod.Status.ContainerStatuses[i]
	}
	var out []Container
	for _, c := range pod.Spec.Containers {
		ct := Container{Name: c.Name, Image: c.Image}
		if cs := statuses[c.Name]; cs != nil {
			if ct.Image == "" {
				ct.Image = cs.Image
			}
			ct.RestartCount = cs.RestartCount
			ct.Current = containerState(cs.State)
			if t := cs.LastTerminationState.Terminated; t != nil {
				ct.LastTermination = &Termination{
					ExitCode:   t.ExitCode,
					Signal:     nonZero(t.Signal),
					Reason:     t.Reason,
					StartedAt:  timePtr(t.StartedAt),
					FinishedAt: timePtr(t.FinishedAt),
				}
			}
		}
		out = append(out, ct)
	}
	return out
}

// containerState is s as stored, nil when the kubelet reports no state.
func containerState(s corev1.ContainerState) *ContainerState {
	switch {
	case s.Terminated != nil:
		t := s.Terminated
		code := t.ExitCode
		return &ContainerState{
			State:      ContainerTerminated,
			Reason:     t.Reason,
			Message:    t.Message,
			ExitCode:   &code,
			Signal:     nonZero(t.Signal),
			StartedAt:  timePtr(t.StartedAt),
			FinishedAt: timePtr(t.FinishedAt),
		}
	case s.Running != nil:
		return &ContainerState{State: ContainerRunning, StartedAt: timePtr(s.Running.StartedAt)}
	case s.Waiting != nil:
		return &ContainerState{State: ContainerWaiting, Reason: s.Waiting.Reason, Message: s.Waiting.Message}
	}
	return nil
}

func nonZero(v int32) *int32 {
	if v == 0 {
		return nil
	}
	return &v
}

func timePtr(t metav1.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// withIdentityLabels is labels, the top owner's, with the workload id, uid and
// workspace of the Pod, which its workload's row is written from. The top owner
// can be another workload's: an EphemeralRunner's is the runner scale set. Its
// own three labels are kept only where the Pod lacks one and both name the same
// workload, so the instance never has the id of one and the uid of the other.
func withIdentityLabels(labels, podLabels map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+3)
	for k, v := range labels {
		out[k] = v
	}
	differs := func(k string) bool { return podLabels[k] != "" && labels[k] != "" && podLabels[k] != labels[k] }
	another := differs(WorkloadIDLabel) || differs(WorkloadUIDLabel)
	for _, k := range []string{WorkloadIDLabel, WorkloadUIDLabel, WorkspaceIDLabel} {
		if podLabels[k] != "" {
			out[k] = podLabels[k]
		} else if another {
			delete(out, k)
		}
	}
	return out
}

// podState is the workload_instances state of a Pod phase.
func podState(phase corev1.PodPhase) string {
	switch phase {
	case corev1.PodPending:
		return "PENDING"
	case corev1.PodRunning:
		return "RUNNING"
	case corev1.PodSucceeded:
		return "COMPLETED"
	case corev1.PodFailed:
		return "FAILED"
	case "":
		return "PENDING"
	default:
		return string(phase)
	}
}

func podIP(pod *corev1.Pod) string {
	if ip := strings.TrimSpace(pod.Status.PodIP); ip != "" {
		return ip
	}
	for _, pip := range pod.Status.PodIPs {
		if ip := strings.TrimSpace(pip.IP); ip != "" {
			return ip
		}
	}
	return ""
}

// podGPUCount sums each container's GPU limit, or its request without one.
func podGPUCount(pod *corev1.Pod, gpuResource string) int {
	name := corev1.ResourceName(gpuResource)
	total := 0
	for _, c := range pod.Spec.Containers {
		q, ok := c.Resources.Limits[name]
		if !ok {
			q, ok = c.Resources.Requests[name]
		}
		if ok {
			total += int(q.Value())
		}
	}
	return total
}

// mainContainer is the container SaFE names as the main one, else the first.
func mainContainer(pod *corev1.Pod) *corev1.Container {
	if name := pod.Annotations[MainContainerAnnotation]; name != "" {
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == name {
				return &pod.Spec.Containers[i]
			}
		}
	}
	if len(pod.Spec.Containers) > 0 {
		return &pod.Spec.Containers[0]
	}
	return nil
}

// podEnd is when a terminal Pod ended and its main container's exit code. The
// end is the main container's finish, else the first finished container's,
// else the deletion time or now: a terminal Pod is never left without an end.
func podEnd(pod *corev1.Pod, now time.Time) (*time.Time, *int32) {
	var end *time.Time
	var code *int32
	mainName := ""
	if c := mainContainer(pod); c != nil {
		mainName = c.Name
	}
	for _, cs := range pod.Status.ContainerStatuses {
		term := cs.State.Terminated
		if term == nil {
			continue
		}
		if cs.Name == mainName || code == nil {
			c := term.ExitCode
			code = &c
			if !term.FinishedAt.IsZero() {
				t := term.FinishedAt.Time
				end = &t
			}
			if cs.Name == mainName {
				break
			}
		}
	}
	if end == nil {
		t := now
		if pod.DeletionTimestamp != nil && !pod.DeletionTimestamp.IsZero() {
			t = pod.DeletionTimestamp.Time
		}
		end = &t
	}
	return end, code
}

// controllerRef is the Pod's (or object's) controller owner, else its first owner.
func controllerRef(refs []metav1.OwnerReference) *metav1.OwnerReference {
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	if len(refs) > 0 {
		return &refs[0]
	}
	return nil
}

// AncestorRow is one workload of a SaFE workload's parent chain as stored.
type AncestorRow struct {
	UID       string
	Name      string
	Namespace string
	User      string
	Kind      string
}

// Info is the pod index entry of d: the root of its workload and every other
// workload above the Pod as an ancestor. safeChain is the SaFE workload's
// parent chain as stored, the workload first and the root last; without it
// the workload is its own root. What the Pod tells of its own workload wins
// over the stored row.
func (d Derived) Info(safeChain []AncestorRow) *cache.WorkloadInfo {
	var ancestors []string
	for _, o := range d.Owners {
		ancestors = append(ancestors, o.UID)
	}
	own := cache.WorkloadInfo{
		WorkloadName: d.Workload.Name,
		WorkloadUID:  d.Workload.UID,
		WorkloadID:   d.Workload.Name,
		Workspace:    d.Workload.Workspace,
		User:         d.Workload.User,
		Namespace:    d.Workload.Workspace,
		InfraType:    infraKubernetes,
		Type:         d.Workload.Kind,
	}
	if own.WorkloadUID == "" {
		if n := len(d.Owners); n > 0 {
			// No SaFE workload row: the top of the owner chain is the root.
			own.WorkloadUID = d.Owners[n-1].UID
		} else {
			own.WorkloadUID = d.Instance.UID
		}
		return cache.NewWorkloadInfo(own, ancestors...)
	}
	if len(safeChain) <= 1 {
		return cache.NewWorkloadInfo(own, ancestors...)
	}
	for _, a := range safeChain[:len(safeChain)-1] {
		ancestors = append(ancestors, a.UID)
	}
	root := safeChain[len(safeChain)-1]
	return cache.NewWorkloadInfo(cache.WorkloadInfo{
		WorkloadName: root.Name,
		WorkloadUID:  root.UID,
		WorkloadID:   own.WorkloadID,
		Workspace:    own.Workspace,
		User:         firstNonEmpty(root.User, own.User),
		Namespace:    firstNonEmpty(root.Namespace, own.Namespace),
		InfraType:    infraKubernetes,
		Type:         root.Kind,
	}, ancestors...)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

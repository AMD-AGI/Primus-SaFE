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
}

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

	return Derived{Workload: wl, Owners: chain.Owners, Instance: inst}
}

// withIdentityLabels is labels with the Pod's workload id and uid labels where
// labels lacks them, so the instance can be told a SaFE Pod by them.
func withIdentityLabels(labels, podLabels map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+2)
	for k, v := range labels {
		out[k] = v
	}
	for _, k := range []string{WorkloadIDLabel, WorkloadUIDLabel} {
		if _, ok := out[k]; !ok && podLabels[k] != "" {
			out[k] = podLabels[k]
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

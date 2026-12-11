/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	GPUUtilizationKind = "GPUUtilization"
	// GPUUtilizationNamespace is where dataplane-api writes the objects, on each data-plane cluster.
	GPUUtilizationNamespace = "primus-safe-dataplane"
	// GPUUtilizationWindowsConfigMap lists the windows the data plane computes, in its namespace. Each
	// writer owns one key, whose value is a list of durations such as "30m,2h".
	GPUUtilizationWindowsConfigMap = "gpu-utilization-windows"
	// GPUUtilizationSubjectLabel is "workload" or "node", so a reader can list one kind.
	GPUUtilizationSubjectLabel = PrimusSafePrefix + "gpu-utilization.subject"

	GPUUtilizationSubjectWorkload = "Workload"
	GPUUtilizationSubjectNode     = "Node"

	gpuUtilizationWorkloadPrefix = "workload-"
	gpuUtilizationNodePrefix     = "node-"
)

// GPUUtilizationSubject is what an object measures: a workload or a node.
type GPUUtilizationSubject struct {
	// Kind is Workload or Node.
	Kind string `json:"kind"`
	// SafeUID is the SaFE Workload's uid; empty for a workload SaFE did not submit.
	SafeUID string `json:"safeUid,omitempty"`
	// ID is the SaFE Workload's name.
	ID string `json:"id,omitempty"`
	// UID is the uid of the object running on the cluster, such as a PyTorchJob.
	UID string `json:"uid,omitempty"`
	// Namespace of a workload.
	Namespace string `json:"namespace,omitempty"`
	// Name is the node's name, or the workload's name on the cluster.
	Name string `json:"name,omitempty"`
}

// GPUUtilizationNode is one node's peak over a window.
type GPUUtilizationNode struct {
	Node string `json:"node"`
	// Max is the highest per-step average of the node's GPUs, in percent.
	Max float64 `json:"max"`
	// Samples is the number of steps the node reported in.
	Samples int `json:"samples"`
}

// GPUUtilizationWindow is a workload's utilization over one trailing window ending at observedAt,
// read every step. At each step the workload's value is the mean of its nodes reporting then, each
// node being the mean of its GPUs, so nodes weigh equally whatever their GPU count.
type GPUUtilizationWindow struct {
	// Window is the length, such as "30m" or "2h".
	Window string `json:"window"`
	// Max is the highest value over the steps with one, in percent.
	Max float64 `json:"max"`
	// Avg is the mean over the steps with a value, in percent.
	Avg float64 `json:"avg"`
	// Samples is the number of steps with a value.
	Samples int `json:"samples"`
	// ExpectedSamples is window / step, the samples of a fully covered window.
	ExpectedSamples int `json:"expectedSamples"`
	// +optional
	Nodes []GPUUtilizationNode `json:"nodes,omitempty"`
}

// GPUUtilizationGPUs are a node's GPUs.
type GPUUtilizationGPUs struct {
	Total     int `json:"total"`
	Allocated int `json:"allocated"`
}

// GPUUtilizationStatus is everything an object holds; there is no spec.
type GPUUtilizationStatus struct {
	Subject GPUUtilizationSubject `json:"subject"`
	// ObservedAt is when the values were computed. A reader treats an object not updated for more
	// than 3 minutes as unavailable.
	ObservedAt metav1.Time `json:"observedAt"`
	// Step is the resolution the values are read at, such as "1m".
	Step string `json:"step"`
	// Current is the average over the last 15 minutes, in percent; absent without a sample.
	// +optional
	Current *float64 `json:"current,omitempty"`
	// Avg3h is the average over the last 3 hours, in percent; absent without a sample.
	// +optional
	Avg3h *float64 `json:"avg3h,omitempty"`
	// Windows are the workload's windows listed in the gpu-utilization-windows ConfigMap.
	// +optional
	Windows []GPUUtilizationWindow `json:"windows,omitempty"`
	// GPUs are a node's GPUs.
	// +optional
	GPUs *GPUUtilizationGPUs `json:"gpus,omitempty"`
	// EndedAt is when the workload ended; its object is deleted an hour later and no longer updated.
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`
}

// GPUUtilization is the GPU utilization of one workload or one node of a data-plane cluster, written
// every minute by dataplane-api and read by the management plane.
//
// +genclient
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=gpuutil
// +kubebuilder:printcolumn:name="Subject",type=string,JSONPath=`.status.subject.kind`
// +kubebuilder:printcolumn:name="Current",type=number,JSONPath=`.status.current`
// +kubebuilder:printcolumn:name="Avg3h",type=number,JSONPath=`.status.avg3h`
// +kubebuilder:printcolumn:name="Observed",type=date,JSONPath=`.status.observedAt`
type GPUUtilization struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status GPUUtilizationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type GPUUtilizationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUUtilization `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GPUUtilization{}, &GPUUtilizationList{})
}

// GPUUtilizationWorkloadName is the object name of a workload by its SaFE uid, or by the uid of its
// object on the cluster when SaFE did not submit it.
func GPUUtilizationWorkloadName(uid string) string { return gpuUtilizationWorkloadPrefix + uid }

// GPUUtilizationNodeName is the object name of a node.
func GPUUtilizationNodeName(node string) string { return gpuUtilizationNodePrefix + node }

// IsWorkload reports whether the object measures a workload.
func (g *GPUUtilization) IsWorkload() bool {
	return g != nil && (g.Status.Subject.Kind == GPUUtilizationSubjectWorkload ||
		g.Status.Subject.Kind == "" && strings.HasPrefix(g.Name, gpuUtilizationWorkloadPrefix))
}

// Window returns the window of length d, nil when the object does not hold it.
func (g *GPUUtilization) Window(d time.Duration) *GPUUtilizationWindow {
	if g == nil || d <= 0 {
		return nil
	}
	for i := range g.Status.Windows {
		if w, err := time.ParseDuration(g.Status.Windows[i].Window); err == nil && w == d {
			return &g.Status.Windows[i]
		}
	}
	return nil
}

// FormatGPUUtilizationWindow writes a window as the objects and the ConfigMap do: whole hours as "2h",
// anything else in minutes, seconds only below a minute.
func FormatGPUUtilizationWindow(d time.Duration) string {
	switch {
	case d > 0 && d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	default:
		return fmt.Sprintf("%ds", d/time.Second)
	}
}

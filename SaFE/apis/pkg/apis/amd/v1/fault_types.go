/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type FaultPhase string

const (
	FaultKind                      = "Fault"
	FaultPhaseSucceeded FaultPhase = "Succeeded"
	FaultPhaseFailed    FaultPhase = "Failed"
)

type FaultNode struct {
	// The cluster which fault belongs to
	ClusterName string `json:"clusterName"`
	// Fault-associated admin node name
	AdminName string `json:"adminName"`
}

// FaultSourceAlert is the Source of a Fault the firing alerts of an AlertRule make.
const FaultSourceAlert = "alert"

// Why a Fault from alerts does not isolate its node.
const (
	// FaultNoAction: the rule asks to record the Fault only.
	FaultNoAction = "NoAction"
	// FaultHourlyLimit: as many nodes of the cluster were isolated within an hour as may be.
	FaultHourlyLimit = "HourlyLimit"
	// FaultClusterLimit: as many nodes of the cluster are isolated as may be.
	FaultClusterLimit = "ClusterLimit"
	// FaultVirtualNode: the taints of a virtual node do not reach the cluster.
	FaultVirtualNode = "VirtualNode"
	// FaultStopped: a person ended the isolation while the alerts were firing.
	FaultStopped = "Stopped"
)

type FaultSpec struct {
	// The id used by NodeAgent for monitoring.
	MonitorId string `json:"monitorId"`
	// Fault message
	Message string `json:"message,omitempty"`
	// Node information related to the fault
	Node *FaultNode `json:"node,omitempty"`
	// Handling actions for the fault. e.g. reboot,taint
	Action string `json:"action,omitempty"`
	// Whether the fault is auto repaired or not. default true
	IsAutoRepairEnabled bool `json:"isAutoRepairEnabled,omitempty"`
	// Source is alert for a Fault from alerts, and empty for the others.
	// +optional
	Source string `json:"source,omitempty"`
	// Severity is the AlertRule's, for a Fault from alerts.
	// +optional
	Severity string `json:"severity,omitempty"`
	// NotIsolatedReason is why a Fault from alerts has no action. It is decided when the Fault is made, or when a
	// person stops it, and not again: the node is not isolated later on its own.
	// +optional
	NotIsolatedReason string `json:"notIsolatedReason,omitempty"`
	// StoppedBy is who stopped a Fault from alerts while they were firing, and StoppedAt when. The Fault stays until
	// they resolve, so they do not make another.
	// +optional
	StoppedBy string `json:"stoppedBy,omitempty"`
	// +optional
	StoppedAt *metav1.Time `json:"stoppedAt,omitempty"`
}

// FaultAlert is an alert of a Fault.
type FaultAlert struct {
	// ID is the alert's id in the alert center: <cluster>.<object name without its prefix>.
	ID string `json:"id"`
	// StartsAt is when its last firing began.
	StartsAt metav1.Time `json:"startsAt"`
	// ResolvedAt is when it resolved; empty while it fires, and while it is stale.
	// +optional
	ResolvedAt *metav1.Time `json:"resolvedAt,omitempty"`
	// Stale is set while the alert is over only because its source stopped reporting it, or because its object went
	// before it resolved, neither of which is a recovery.
	// +optional
	Stale bool `json:"stale,omitempty"`
}

type FaultStatus struct {
	// The status of fault, e.g. Succeeded, Failed
	Phase FaultPhase `json:"phase,omitempty"`
	// The last update time of fault
	UpdateTime *metav1.Time `json:"updateTime,omitempty"`
	// Alerts are the alerts of a Fault from alerts, at most 50; AlertCount counts the others too.
	// +optional
	// +listType=map
	// +listMapKey=id
	Alerts []FaultAlert `json:"alerts,omitempty"`
	// +optional
	AlertCount int32 `json:"alertCount,omitempty"`
	// RecoveredAt is since when every alert has been resolved.
	// +optional
	RecoveredAt *metav1.Time `json:"recoveredAt,omitempty"`
	// NotifiedAt is when the rule's channels were told that a limit kept the node from being isolated, or that only
	// stale alerts keep it isolated.
	// +optional
	NotifiedAt *metav1.Time `json:"notifiedAt,omitempty"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-fault,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=faults,verbs=create;update,versions=v1,name=mfault.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-fault,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=faults,verbs=create;update,versions=v1,name=vfault.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:rbac:groups=amd.com,resources=faults,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=faults/status,verbs=get;update;patch

type Fault struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FaultSpec   `json:"spec,omitempty"`
	Status FaultStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type FaultList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Fault `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Fault{}, &FaultList{})
}

// IsFromAlerts reports whether the firing alerts of an AlertRule made the fault.
func (f *Fault) IsFromAlerts() bool {
	return f != nil && f.Spec.Source == FaultSourceAlert
}

// IsEnd returns true if the fault has ended (completed or failed).
func (f *Fault) IsEnd() bool {
	if f != nil && f.Status.Phase != "" {
		return true
	}
	return false
}

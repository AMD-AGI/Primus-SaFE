/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"slices"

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

// FaultWorkload is a workload the platform ended. The Fault keeps what is told of it, since the workload may be gone by
// then.
type FaultWorkload struct {
	ClusterName string `json:"clusterName"`
	// ID is the Workload's name.
	ID string `json:"id"`
	// +optional
	UID string `json:"uid,omitempty"`
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// +optional
	Kind string `json:"kind,omitempty"`
	// +optional
	Workspace string `json:"workspace,omitempty"`
	// OwnerID is the ID of the User who submitted it, and Owner the name.
	// +optional
	OwnerID string `json:"ownerId,omitempty"`
	// +optional
	Owner string `json:"owner,omitempty"`
	// Signal is the signal of the rule that has the cause.
	Signal string       `json:"signal"`
	Cause  FailureCause `json:"cause"`
	// NodeName is the admin node of the pod the platform ended.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// EndedAt is when the pod was ended.
	EndedAt metav1.Time `json:"endedAt"`
}

// FaultSourceRule is the Source of a Fault the signals of a FaultRule make.
const FaultSourceRule = "rule"

// Why a Fault of a FaultRule does not isolate its node.
const (
	// FaultNotRequested: no signal of the rule asks for it.
	FaultNotRequested = "NotRequested"
	// FaultLightSignal: the rule has a signal that asks for it, but it has not held.
	FaultLightSignal = "LightSignal"
	// FaultObserved: the signal that asks for it is only observed, so it would have been isolated.
	FaultObserved = "Observed"
	// FaultClusterLimit: as many nodes of the cluster are isolated as may be. It is isolated once one is released.
	FaultClusterLimit = "ClusterLimit"
	// FaultVirtualNode: the taints of a virtual node do not reach the cluster.
	FaultVirtualNode = "VirtualNode"
	// FaultSilenced: a silence matched when it would have been isolated. It is once the silence ends.
	FaultSilenced = "Silenced"
	// FaultStopped: a person stopped the fault while its signals held.
	FaultStopped = "Stopped"
)

// Why a Fault of a FaultRule ended.
const (
	FaultEndRecovered    = "Recovered"
	FaultEndStopped      = "Stopped"
	FaultEndRuleDisabled = "RuleDisabled"
	// FaultEndWorkloadEnded: the workload had ended already, and the fault is its record.
	FaultEndWorkloadEnded = "WorkloadEnded"
)

// The kinds of signal, named after the fields of FaultSource.
const (
	FaultSignalMetric        = "metric"
	FaultSignalLog           = "log"
	FaultSignalNodeCondition = "nodeCondition"
	FaultSignalFailureCause  = "failureCause"
)

type FaultSpec struct {
	// The id used by NodeAgent for monitoring. For a Fault of a FaultRule it is the rule's ID.
	MonitorId string `json:"monitorId"`
	// Fault message
	Message string `json:"message,omitempty"`
	// Node information related to the fault
	Node *FaultNode `json:"node,omitempty"`
	// Workload is the workload the fault is about, for one the platform ended.
	// +optional
	Workload *FaultWorkload `json:"workload,omitempty"`
	// Handling actions for the fault. e.g. reboot,taint
	Action string `json:"action,omitempty"`
	// Whether the fault is auto repaired or not. default true
	IsAutoRepairEnabled bool `json:"isAutoRepairEnabled,omitempty"`
	// Source is rule for a Fault of a FaultRule, and empty for the others.
	// +optional
	Source string `json:"source,omitempty"`
	// Rule is the FaultRule.
	// +optional
	Rule string `json:"rule,omitempty"`
	// Severity is the FaultRule's.
	// +optional
	Severity string `json:"severity,omitempty"`
	// CheckIds are the checks of the node-agent among the signals that have held, by which failover knows the Fault.
	// +optional
	// +listType=set
	CheckIds []string `json:"checkIds,omitempty"`
	// NotIsolatedReason is why a Fault of a FaultRule has no action. It is worked out again as the rule, its signals and
	// the isolated nodes change.
	// +optional
	NotIsolatedReason string `json:"notIsolatedReason,omitempty"`
	// StoppedBy is who stopped a Fault of a FaultRule while its signals held, and StoppedAt when. The Fault stays until
	// they are gone, so they do not make another.
	// +optional
	StoppedBy string `json:"stoppedBy,omitempty"`
	// +optional
	StoppedAt *metav1.Time `json:"stoppedAt,omitempty"`
}

// FaultSignal is a signal of a FaultRule that has held during the Fault.
type FaultSignal struct {
	// Source is the name of the signal in the rule.
	Source string `json:"source"`
	// Kind is metric, log, nodeCondition or failureCause.
	Kind string `json:"kind"`
	// Active is set while the signal holds, or while it cannot be seen after it held.
	Active bool `json:"active"`
	// Lost is set while an active signal is not reported any more, which is not a recovery.
	// +optional
	Lost bool `json:"lost,omitempty"`
	// StartsAt is when it last began to hold.
	StartsAt metav1.Time `json:"startsAt"`
	// EndsAt is when it was gone; empty while it is active.
	// +optional
	EndsAt *metav1.Time `json:"endsAt,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Alerts are the names of the data plane's Alerts the signal is active for, at most 20.
	// +optional
	// +listType=set
	Alerts []string `json:"alerts,omitempty"`
}

// FaultAffectedWorkload is a workload that ran on a node when its Fault began.
type FaultAffectedWorkload struct {
	ID string `json:"id"`
	// +optional
	UID string `json:"uid,omitempty"`
	// +optional
	Kind string `json:"kind,omitempty"`
	// +optional
	Workspace string `json:"workspace,omitempty"`
	// +optional
	OwnerID string `json:"ownerId,omitempty"`
	// +optional
	Owner string `json:"owner,omitempty"`
	// Unattended is set for one its owner is not told of, since whoever made it looks after it: a sandbox, a runner of a
	// scale set, or a workload of an OpsJob.
	// +optional
	Unattended bool `json:"unattended,omitempty"`
}

type FaultStatus struct {
	// The status of fault, e.g. Succeeded, Failed
	Phase FaultPhase `json:"phase,omitempty"`
	// The last update time of fault
	UpdateTime *metav1.Time `json:"updateTime,omitempty"`
	// Signals are the signals of a Fault of a FaultRule that have held.
	// +optional
	// +listType=map
	// +listMapKey=source
	Signals []FaultSignal `json:"signals,omitempty"`
	// RecoveredAt is since when every signal has been gone.
	// +optional
	RecoveredAt *metav1.Time `json:"recoveredAt,omitempty"`
	// IsolationSource is the signal the node is isolated for, or would be.
	// +optional
	IsolationSource string `json:"isolationSource,omitempty"`
	// IsolatedAt is when the node was last isolated, and ReleasedAt when it was released.
	// +optional
	IsolatedAt *metav1.Time `json:"isolatedAt,omitempty"`
	// +optional
	ReleasedAt *metav1.Time `json:"releasedAt,omitempty"`
	// Affected are the workloads that ran on the node when the Fault began, at most 100; AffectedCount counts the others too.
	// +optional
	// +listType=map
	// +listMapKey=id
	Affected []FaultAffectedWorkload `json:"affected,omitempty"`
	// +optional
	AffectedCount int32 `json:"affectedCount,omitempty"`
	// EndReason is why the Fault ended: Recovered, Stopped or RuleDisabled. It is written before the object is deleted.
	// +optional
	EndReason string `json:"endReason,omitempty"`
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

// IsFromRule reports whether a FaultRule made the fault, or took it over.
func (f *Fault) IsFromRule() bool {
	return f != nil && f.Spec.Source == FaultSourceRule
}

// SignalLost reports whether a signal of the fault is not reported any more.
func (f *Fault) SignalLost() bool {
	return f != nil && slices.ContainsFunc(f.Status.Signals, func(s FaultSignal) bool { return s.Active && s.Lost })
}

// IsEnd returns true if the fault has ended (completed or failed).
func (f *Fault) IsEnd() bool {
	if f != nil && f.Status.Phase != "" {
		return true
	}
	return false
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AlertKind = "Alert"
	// AlertNamespace is where dataplane-api writes the Alert objects, on each data-plane cluster, and where the
	// alert controller writes the rules vmalert and dataplane-api read. The alert center requires the data plane
	// installed in it.
	AlertNamespace = "primus-safe-dataplane"
	// AlertNamePrefix starts the name of an Alert object, which goes on with the first 16 hex digits of
	// its fingerprint.
	AlertNamePrefix = "alert-"
	// AlertRuleLabel and AlertSeverityLabel let a reader list the objects of one rule or severity.
	AlertRuleLabel     = PrimusSafePrefix + "alert.rule"
	AlertSeverityLabel = PrimusSafePrefix + "alert.severity"
	// AlertStaleLabel, "true", marks a resolved alert no source reported resolved: its source stopped reporting it,
	// as when vmalert or the metrics store is down, so what it told of may still be so. An alert of a log rule, which
	// resolves once its lines stop, is not marked.
	AlertStaleLabel = PrimusSafePrefix + "alert.stale"

	AlertStateFiring   = "firing"
	AlertStateResolved = "resolved"

	// The subject kinds, spelled as GPUUtilization's.
	AlertSubjectNode     = GPUUtilizationSubjectNode
	AlertSubjectWorkload = GPUUtilizationSubjectWorkload
	AlertSubjectCluster  = "Cluster"
	// AlertSubjectWorkspace is that of an alert that counts the workloads of a workspace.
	AlertSubjectWorkspace = "Workspace"
)

// AlertSubject is what an alert is about: a node, a workload, a workspace, or the cluster when the alert names none.
type AlertSubject struct {
	// Kind is Node, Workload, Workspace or Cluster.
	Kind string `json:"kind"`
	// Name is the node's or the workspace's name, or the workload's: the SaFE Workload's name, which is its ID, or the name
	// on the cluster of a workload SaFE did not submit.
	// +optional
	Name string `json:"name,omitempty"`
	// Node is the node the alert is on: the node itself, or the node of a GPU, an RDMA device or a
	// workload's pod.
	// +optional
	Node string `json:"node,omitempty"`
	// SafeUID is the SaFE Workload's uid; empty for a workload SaFE did not submit.
	// +optional
	SafeUID string `json:"safeUid,omitempty"`
	// ID is the SaFE Workload's name.
	// +optional
	ID string `json:"id,omitempty"`
	// UID is the uid of the workload's object on the cluster, such as a PyTorchJob.
	// +optional
	UID string `json:"uid,omitempty"`
	// Namespace of a workload.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AlertStatus is everything an Alert holds; there is no spec.
type AlertStatus struct {
	// Fingerprint identifies the alert: its rule and the labels that name what it is about.
	Fingerprint string `json:"fingerprint"`
	// State is firing or resolved.
	State string `json:"state"`
	// Rule is the alert's name, the AlertRule's for the rules SaFE manages.
	Rule string `json:"rule"`
	// Severity is info, warning or critical.
	Severity string `json:"severity"`
	// Source is metric, log or agent, or dataplane-api for the alert it raises itself when there are
	// more alerts than objects.
	Source  string       `json:"source"`
	Subject AlertSubject `json:"subject"`
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// StartsAt is when the current firing began.
	StartsAt metav1.Time `json:"startsAt"`
	// LastSeenAt is when the source last reported the alert firing, updated at most every 5 minutes
	// while it fires.
	LastSeenAt metav1.Time `json:"lastSeenAt"`
	// EndsAt is when the alert resolved; the object is deleted 24 hours later.
	// +optional
	EndsAt *metav1.Time `json:"endsAt,omitempty"`
	// Count is how many times the alert has started firing.
	Count int64 `json:"count"`
	// FiringID identifies the current firing: the id of its row in alert_events, the same from its start to its
	// resolve and higher for every later firing. Unlike Count, which falls as retention deletes old rows, it never
	// goes back.
	// +optional
	FiringID int64 `json:"firingId,omitempty"`
}

// Alert is one alert of a data-plane cluster, firing or resolved in the last 24 hours, written by
// dataplane-api from its record in alert_events and watched by the management plane, which silences,
// groups and sends it.
//
// +genclient
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Rule",type=string,JSONPath=`.status.rule`
// +kubebuilder:printcolumn:name="Severity",type=string,JSONPath=`.status.severity`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.subject.node`
// +kubebuilder:printcolumn:name="Subject",type=string,JSONPath=`.status.subject.name`
// +kubebuilder:printcolumn:name="Started",type=date,JSONPath=`.status.startsAt`
type Alert struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status AlertStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type AlertList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Alert `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Alert{}, &AlertList{})
}

// AlertName is the object name of an alert with the fingerprint, a hex SHA-256.
func AlertName(fingerprint string) string {
	if len(fingerprint) > 16 {
		fingerprint = fingerprint[:16]
	}
	return AlertNamePrefix + fingerprint
}

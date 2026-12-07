/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */
package v1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AddonKind = "Addon"

	// AddonConditionHealthy reports whether the services an Addon installed are alive, as probed by the Addon controller.
	// It is absent until the first probe. Its observedGeneration is the Addon generation the probe saw.
	AddonConditionHealthy = "Healthy"

	// Reasons of AddonConditionHealthy.
	AddonHealthyReasonHealthy            = "Healthy"
	AddonHealthyReasonWorkloadsNotReady  = "WorkloadsNotReady"
	AddonHealthyReasonHealthCheckFailed  = "HealthCheckFailed"
	AddonHealthyReasonClusterUnreachable = "ClusterUnreachable"
	// AddonHealthyReasonReleaseNotFound is set, with status Unknown, when the helm release is not installed.
	AddonHealthyReasonReleaseNotFound = "ReleaseNotFound"
	// AddonHealthyReasonNoWorkloads is set, with status Unknown, when the release manifest has no Pod or workload and
	// no Service declaring a health check, so there is nothing to probe.
	AddonHealthyReasonNoWorkloads = "NoWorkloads"
	// AddonHealthyReasonNotDeployed is set, with status Unknown, on an Addon whose current spec helm has not deployed
	// (installing, upgrading or failed): what was probed before no longer holds.
	AddonHealthyReasonNotDeployed = "NotDeployed"
)

type AddonPhaseType string

const (
	AddonCreating AddonPhaseType = "creating"
	AddonDeleting AddonPhaseType = "deleting"
	AddonRunning                 = "running"
	AddonDeleted                 = "deleted"
	AddonDeployed                = "deployed"
	// From running to failed
	AddonFailed = "failed"
	// If the creation process fails, it is in error state
	AddonError = "error"
)

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:rbac:groups=amd.com,resources=addons,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=addons/status,verbs=get;update;patch
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-addon,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=addons,verbs=create;update,versions=v1,name=vaddon.kb.io,admissionReviewVersions={v1,v1beta1}

type Addon struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AddonSpec   `json:"spec,omitempty"`
	Status AddonStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

type AddonList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Addon `json:"items"`
}

type AddonSpec struct {
	Cluster     *corev1.ObjectReference `json:"cluster"`
	AddonSource AddonSource             `json:"addonSource,omitempty"`
}

type AddonSource struct {
	HelmRepository *HelmRepository `json:"helm,omitempty"`
}

type HelmRepository struct {
	ReleaseName     string                  `json:"releaseName"`
	PlainHTTP       bool                    `json:"plainHttp,omitempty"`
	ChartVersion    string                  `json:"chartVersion,omitempty"`
	Namespace       string                  `json:"namespace,omitempty"`
	Values          string                  `json:"values,omitempty"`
	PreviousVersion *int                    `json:"previousVersion,omitempty"`
	Template        *corev1.ObjectReference `json:"template,omitempty"`
	URL             string                  `json:"url,omitempty"`
}

type AddonStatus struct {
	Phase             AddonPhaseType    `json:"phase"`
	AddonSourceStatus AddonSourceStatus `json:"addonSourceStatus,omitempty"`
	// Conditions are written only by the Addon controller, which also runs the health probe. A JSON merge patch
	// replaces the whole list, so a patch that changes them must use an optimistic lock
	// (client.MergeFromWithOptimisticLock) and must not be built from a stale copy.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// IsHealthy returns the Addon's Healthy condition: healthy is its value, and known is false while it is absent,
// Unknown, or from a probe of an earlier generation, so a spec change is not reported healthy before it is probed.
func (a *Addon) IsHealthy() (healthy, known bool) {
	if a == nil {
		return false, false
	}
	c := meta.FindStatusCondition(a.Status.Conditions, AddonConditionHealthy)
	if c == nil || c.Status == metav1.ConditionUnknown || c.ObservedGeneration != a.Generation {
		return false, false
	}
	return c.Status == metav1.ConditionTrue, true
}

// SetHealthy sets the Addon's Healthy condition for its current generation.
func (a *Addon) SetHealthy(status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
		Type: AddonConditionHealthy, Status: status, Reason: reason, Message: message, ObservedGeneration: a.Generation,
	})
}

type AddonSourceStatus struct {
	HelmRepositoryStatus *HelmRepositoryStatus `json:"helm"`
}

type HelmRepositoryStatus struct {
	// FirstDeployed is when the release was first deployed.
	FirstDeployed metav1.Time `json:"firstDeployed,omitempty"`
	// LastDeployed is when the release was last deployed.
	LastDeployed metav1.Time `json:"lastDeployed,omitempty"`
	// Deleted tracks when this object was deleted.
	Deleted metav1.Time `json:"deleted,omitempty"`
	// Description is human-friendly "log entry" about this release.
	Description string `json:"description,omitempty"`
	// Status is the current state of the release
	Status string `json:"status,omitempty"`
	// Contains the rendered templates/NOTES.txt if available
	Notes string `json:"notes,omitempty"`
	// Contains the deployed resources information
	//Resources    map[string][]runtime.Object `json:"resources,omitempty"`
	Version         int                     `json:"version,omitempty"`
	ChartVersion    string                  `json:"chartVersion,omitempty"`
	Values          string                  `json:"values,omitempty"`
	PreviousVersion int                     `json:"previousVersion,omitempty"`
	Template        *corev1.ObjectReference `json:"template,omitempty"`
}

func init() {
	SchemeBuilder.Register(&Addon{}, &AddonList{})
}

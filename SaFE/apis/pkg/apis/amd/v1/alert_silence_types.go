/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AlertSilenceKind = "AlertSilence"
)

// +kubebuilder:rbac:groups=amd.com,resources=alertsilences,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-alertsilence,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=alertsilences,verbs=create;update,versions=v1,name=malertsilence.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-alertsilence,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=alertsilences,verbs=create;update,versions=v1,name=valertsilence.kb.io,admissionReviewVersions={v1,v1beta1}

// AlertSilence holds back the notifications of the alerts its matchers all match, from StartsAt to EndsAt. The
// alerts are still recorded on the data plane; only sending stops. Who created it is the user the apiserver
// records (UserIdLabel and UserNameAnnotation), or, for a silence written directly, the Kubernetes user, which the
// webhook records; neither can be changed afterwards. Ending a silence early sets EndsAt to now.
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Starts",type=date,JSONPath=`.spec.startsAt`
// +kubebuilder:printcolumn:name="Ends",type=date,JSONPath=`.spec.endsAt`
// +kubebuilder:printcolumn:name="Comment",type=string,JSONPath=`.spec.comment`
type AlertSilence struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec AlertSilenceSpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// AlertSilenceList contains a list of AlertSilence.
type AlertSilenceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AlertSilence `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.endsAt >= self.startsAt",message="endsAt must not be before startsAt"
type AlertSilenceSpec struct {
	// Matchers must all match an alert's labels for the silence to hold it back.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Matchers []AlertMatcher `json:"matchers"`
	StartsAt metav1.Time    `json:"startsAt"`
	EndsAt   metav1.Time    `json:"endsAt"`
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Comment string `json:"comment,omitempty"`
}

type AlertMatcher struct {
	// Name is the alert label, for example alertname or node.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Value is the label's value, or with IsRegex a regular expression the whole value must match.
	Value string `json:"value"`
	// +optional
	IsRegex bool `json:"isRegex,omitempty"`
}

// Active reports whether the silence is in effect at now.
func (s *AlertSilence) Active(now metav1.Time) bool {
	return !now.Before(&s.Spec.StartsAt) && now.Before(&s.Spec.EndsAt)
}

func init() {
	SchemeBuilder.Register(&AlertSilence{}, &AlertSilenceList{})
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	NotificationTemplateKind = "NotificationTemplate"
)

// NotificationTemplateFormat is what a template renders: JSON, whose variables are escaped as JSON strings and whose
// result must be valid JSON, or text.
// +kubebuilder:validation:Enum=json;text
type NotificationTemplateFormat string

const (
	NotificationTemplateJSON NotificationTemplateFormat = "json"
	NotificationTemplateText NotificationTemplateFormat = "text"
)

// +kubebuilder:rbac:groups=amd.com,resources=notificationtemplates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-notificationtemplate,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=notificationtemplates,verbs=create;update;delete,versions=v1,name=vnotificationtemplate.kb.io,admissionReviewVersions={v1,v1beta1}

// NotificationTemplate is the body of a notification, a Go text/template over the alert's variables (Title,
// AlertName, Severity, Labels and the others of the alert center's interface document), for one channel type.
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Channel",type=string,JSONPath=`.spec.channelType`
// +kubebuilder:printcolumn:name="Format",type=string,JSONPath=`.spec.format`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NotificationTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NotificationTemplateSpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// NotificationTemplateList contains a list of NotificationTemplate.
type NotificationTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NotificationTemplate `json:"items"`
}

type NotificationTemplateSpec struct {
	// ChannelType cannot change: the channels and rules using the template were admitted for it.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="channelType cannot be changed; create another template"
	ChannelType NotificationChannelType `json:"channelType"`
	// +optional
	// +kubebuilder:default=text
	Format NotificationTemplateFormat `json:"format,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Body string `json:"body"`
}

func init() {
	SchemeBuilder.Register(&NotificationTemplate{}, &NotificationTemplateList{})
}

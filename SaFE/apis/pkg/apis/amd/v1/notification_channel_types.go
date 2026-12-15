/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	NotificationChannelKind = "NotificationChannel"
	// NotificationChannelDefaultLabel set to "true" on a channel sends it the alerts of no AlertRule: the node
	// checks and the data plane's own alerts.
	NotificationChannelDefaultLabel = PrimusSafePrefix + "notification.default"
)

// NotificationChannelType is how a channel delivers.
// +kubebuilder:validation:Enum=teams;webhook;email
type NotificationChannelType string

const (
	NotificationChannelTeams   NotificationChannelType = "teams"
	NotificationChannelWebhook NotificationChannelType = "webhook"
	NotificationChannelEmail   NotificationChannelType = "email"
)

// +kubebuilder:rbac:groups=amd.com,resources=notificationchannels,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-notificationchannel,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=notificationchannels,verbs=create;update;delete,versions=v1,name=vnotificationchannel.kb.io,admissionReviewVersions={v1,v1beta1}

// NotificationChannel is where alerts are sent: a Teams or webhook address, which is only referenced in a Secret
// and never written in the channel, or a list of e-mail addresses, sent through SaFE's notification framework.
// +genclient
// +genclient:nonNamespaced
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Disabled",type=boolean,JSONPath=`.spec.disabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NotificationChannel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NotificationChannelSpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// NotificationChannelList contains a list of NotificationChannel.
type NotificationChannelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NotificationChannel `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="(self.type == 'teams') == has(self.teams) && (self.type == 'webhook') == has(self.webhook) && (self.type == 'email') == has(self.email)",message="a channel has the block of its type and no other"
type NotificationChannelSpec struct {
	// Type cannot be changed, since the rules sending to the channel chose their templates for it.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="type cannot be changed; create another channel"
	Type NotificationChannelType `json:"type"`
	// +optional
	Teams *URLChannel `json:"teams,omitempty"`
	// +optional
	Webhook *URLChannel `json:"webhook,omitempty"`
	// +optional
	Email *EmailChannel `json:"email,omitempty"`
	// DefaultTemplate is the NotificationTemplate used when a rule names none; the built-in template of the type
	// when left out.
	// +optional
	DefaultTemplate string `json:"defaultTemplate,omitempty"`
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// URLChannel is a channel that posts to an address kept in a Secret.
type URLChannel struct {
	URLSecretRef SecretKeyReference `json:"urlSecretRef"`
}

type EmailChannel struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +listType=set
	Recipients []string `json:"recipients"`
}

// SecretKeyReference names one key of a Secret. The channel is cluster-scoped, so the reference names the Secret's
// namespace too; it must be the platform's namespace, primus-safe, so the sender reads Secrets there only.
type SecretKeyReference struct {
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// URLSecretRef is the Secret key holding the channel's address, nil for a channel without one.
func (s *NotificationChannelSpec) URLSecretRef() *SecretKeyReference {
	switch {
	case s.Type == NotificationChannelTeams && s.Teams != nil:
		return &s.Teams.URLSecretRef
	case s.Type == NotificationChannelWebhook && s.Webhook != nil:
		return &s.Webhook.URLSecretRef
	}
	return nil
}

func init() {
	SchemeBuilder.Register(&NotificationChannel{}, &NotificationChannelList{})
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	AlertRuleKind = "AlertRule"

	// AlertManagedByLabel marks what the alert controller renders into a data plane from the rules (a VMRule, the
	// log rules ConfigMap); it is not edited by hand there.
	AlertManagedByLabel = "primus-safe.amd.com/managed-by"
	// AlertControllerName is the value of AlertManagedByLabel.
	AlertControllerName = "alert-controller"
	// AlertRuleFinalizer holds a rule until what it rendered is removed from every data plane.
	AlertRuleFinalizer = PrimusSafeDomain + "alertrule.finalizer"
	// AlertRuleVMRulePrefix starts the name of the VMRule a metric rule renders into, which goes on
	// with the rule's name.
	AlertRuleVMRulePrefix = "alertrule-"

	// LogRulesConfigMap is the ConfigMap, in primus-safe-dataplane on each data-plane cluster, into which the alert
	// controller renders the log rules that select the cluster: one key per rule, named after it, holding the
	// RenderedLogRule as JSON. dataplane-api's log rule module reads it.
	LogRulesConfigMap = "dataplane-log-rules"
)

// RenderedLogRule is a log rule as the alert controller renders it into LogRulesConfigMap: the rule's log block
// with its name, severity, labels and annotations. A disabled rule is left out.
type RenderedLogRule struct {
	Name     string        `json:"name"`
	Severity AlertSeverity `json:"severity"`
	LogRule
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// AlertRuleType says how a rule is evaluated: a metric rule by vmalert on the data plane, a log rule by
// dataplane-api's log rule module.
// +kubebuilder:validation:Enum=metric;log
type AlertRuleType string

const (
	AlertRuleMetric AlertRuleType = "metric"
	AlertRuleLog    AlertRuleType = "log"
)

// AlertSeverity is how severe an alert is.
// +kubebuilder:validation:Enum=info;warning;critical
type AlertSeverity string

const (
	AlertSeverityInfo     AlertSeverity = "info"
	AlertSeverityWarning  AlertSeverity = "warning"
	AlertSeverityCritical AlertSeverity = "critical"
)

// LogRuleSource is what a log rule counts.
// +kubebuilder:validation:Enum=event;container
type LogRuleSource string

const (
	// LogRuleEvent counts Kubernetes events (the container_event table).
	LogRuleEvent LogRuleSource = "event"
	// LogRuleContainer counts container log lines.
	LogRuleContainer LogRuleSource = "container"
)

// LogPatternType is how a log rule's pattern matches: contains, a substring; regex, a Go regular expression (RE2
// syntax, unanchored). dataplane-api's log rule module applies it to the field itself, in Go, so the webhook and the
// data plane read it with the same engine; it is never handed to OpenSearch as a Lucene regexp.
// +kubebuilder:validation:Enum=contains;regex
type LogPatternType string

const (
	LogPatternContains LogPatternType = "contains"
	LogPatternRegex    LogPatternType = "regex"
)

// LogRuleFields are the fields a log rule may match, by source; the first of each is the default.
var LogRuleFields = map[LogRuleSource][]string{
	LogRuleEvent: {"message", "reason", "event_type", "namespace", "pod_name", "container_name", "involved_kind",
		"involved_name", "source_host", "source_component"},
	LogRuleContainer: {"message"},
}

// +kubebuilder:rbac:groups=amd.com,resources=alertrules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=alertrules/status,verbs=get;update;patch
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-alertrule,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=alertrules,verbs=create;update,versions=v1,name=valertrule.kb.io,admissionReviewVersions={v1,v1beta1}

// AlertRule is a metric or log rule, written by platform administrators in the management cluster. The alert
// controller renders it into each data-plane cluster its selector picks: a metric rule as a VMRule for vmalert, a
// log rule into the ConfigMap dataplane-api's log rule module reads. Alerts it raises are recorded on the data
// plane; the management plane decides whether, and to whom, they are sent.
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Severity",type=string,JSONPath=`.spec.severity`
// +kubebuilder:printcolumn:name="Disabled",type=boolean,JSONPath=`.spec.disabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the rule name must be a DNS label of at most 63 characters, since it names the VMRule group and the alerts' rule label on the data plane"
type AlertRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AlertRuleSpec   `json:"spec,omitempty"`
	Status AlertRuleStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// AlertRuleList contains a list of AlertRule.
type AlertRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AlertRule `json:"items"`
}

// +kubebuilder:validation:XValidation:rule="self.type == 'metric' ? (has(self.metric) && !has(self.log)) : (has(self.log) && !has(self.metric))",message="a metric rule has a metric block and no log block, a log rule a log block and no metric block"
type AlertRuleSpec struct {
	Type AlertRuleType `json:"type"`
	// Clusters are the data-plane clusters the rule runs on: a list of names, or a label selector, as in AddonSuite.
	Clusters SuiteClusterSelector `json:"clusters"`
	Severity AlertSeverity        `json:"severity"`
	// +optional
	Metric *MetricRule `json:"metric,omitempty"`
	// +optional
	Log *LogRule `json:"log,omitempty"`
	// Subject says which object the alert is about, by the alert label that holds it, for example node.
	// +optional
	Subject *AlertRuleSubject `json:"subject,omitempty"`
	// Labels are added to every alert of the rule. alertname, cluster, rule and severity are set by the platform and
	// refused here. vmalert expands each value as it does an annotation, so a value is a template too ({{ $labels.node }});
	// a log rule's labels are expanded the same way. A value that does not parse is refused.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// Annotations are added to every alert of the rule, for example summary. Each value is a Go template as vmalert
	// renders it, with its variables ({{ $labels.node }}, {{ $value }}) and functions; a log rule's alerts are
	// rendered with the same variables. A value that does not parse is refused.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// +optional
	Notification *AlertNotification `json:"notification,omitempty"`
	// Fault makes the rule's firing alerts a Fault of the node each is about, one per node; without it they are
	// only sent.
	// +optional
	Fault *AlertFault `json:"fault,omitempty"`
	// Disabled rules are not rendered into the data planes; their alerts stop.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

type MetricRule struct {
	// Expr is a MetricsQL expression, which vmalert evaluates; every series it returns is an alert.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Expr string `json:"expr"`
	// For is how long the expression must hold before the alert fires.
	// +optional
	For *metav1.Duration `json:"for,omitempty"`
	// KeepFiringFor keeps the alert firing for this long after the expression stops holding.
	// +optional
	KeepFiringFor *metav1.Duration `json:"keepFiringFor,omitempty"`
}

type LogRule struct {
	Source LogRuleSource `json:"source"`
	// Pattern is matched against TargetField of each event or log line.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Pattern string `json:"pattern"`
	// +optional
	// +kubebuilder:default=contains
	PatternType LogPatternType `json:"patternType,omitempty"`
	// TargetField is one of LogRuleFields for the source; message when left out.
	// +optional
	TargetField string `json:"targetField,omitempty"`
	// Threshold is how many matches within Window raise the alert.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	Threshold int32 `json:"threshold,omitempty"`
	// Window is the period the matches are counted over, at most 24 hours, and at least the data plane's
	// evaluation interval and flush interval together (70s by default): a data plane leaves out a rule with
	// a shorter one, which would not count the matches between two evaluations.
	Window metav1.Duration `json:"window"`
}

type AlertRuleSubject struct {
	// Key is the alert label that names the subject, for example node.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
	// Title is how the console names the subject, for example Node.
	// +optional
	Title string `json:"title,omitempty"`
}

// AlertNotification says where a rule's alerts are sent. The webhook checks that the channels and the template exist
// when the rule is written, but they can be deleted or changed afterwards; the alert controller treats a missing
// channel or template as a condition of the rule, not as an error of the whole controller.
type AlertNotification struct {
	// Channels are the NotificationChannels the rule's alerts are sent to, besides the workload's owner and the
	// workspace managers for an alert about a workload.
	// +optional
	// +listType=set
	Channels []string `json:"channels,omitempty"`
	// Template is the NotificationTemplate used instead of each channel's own. Every channel of the rule must be of
	// the template's channel type.
	// +optional
	Template string `json:"template,omitempty"`
}

// AlertFault is the Fault a rule's alerts make of their node, which the alert's node label names. The name of a rule
// with one is at most MaxFaultRuleName characters, since the node's taint is named after it.
type AlertFault struct {
	// Action is taint, which isolates the node, or empty, which only records the Fault. A node over the limits on
	// automatic isolation and a virtual node are only recorded.
	// +optional
	// +kubebuilder:validation:Enum=taint;""
	Action string `json:"action,omitempty"`
	// AutoRepair ends the isolation once the alerts have resolved; when false it stays until the Fault is stopped.
	// +optional
	// +kubebuilder:default=true
	AutoRepair *bool `json:"autoRepair,omitempty"`
}

// MaxFaultRuleName is the longest name of a rule with a fault block: with "primus-safe.alert-" in front it makes a
// taint key of 63 characters.
const MaxFaultRuleName = 45

// IsAutoRepair reports whether the isolation ends with the alerts, the default.
func (f *AlertFault) IsAutoRepair() bool {
	return f == nil || f.AutoRepair == nil || *f.AutoRepair
}

type AlertRuleStatus struct {
	// Clusters is the result of rendering the rule into each selected cluster.
	// +optional
	// +listType=map
	// +listMapKey=name
	Clusters []AlertRuleClusterStatus `json:"clusters,omitempty"`
	// ObservedGeneration is the generation the status was written for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// AlertsWithoutNode is how many firing alerts of a rule with a fault block make no Fault, because they name no
	// node or one their cluster does not have in SaFE.
	// +optional
	AlertsWithoutNode int32 `json:"alertsWithoutNode,omitempty"`
}

type AlertRuleClusterStatus struct {
	Name string `json:"name"`
	// Synced is true once the cluster accepted the rule as it is now: its VMRule or its key of the log rules
	// ConfigMap is written. It does not say that vmalert or dataplane-api loaded it.
	Synced bool `json:"synced"`
	// Written is recorded before the rule is first written to the cluster, so the rule may be there until it is
	// removed; a cluster the rule was never written to holds nothing to remove.
	// +optional
	Written bool `json:"written,omitempty"`
	// Message says why the rule is not synced.
	// +optional
	Message string `json:"message,omitempty"`
}

func init() {
	SchemeBuilder.Register(&AlertRule{}, &AlertRuleList{})
}

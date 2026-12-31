/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"slices"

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
// dataplane-api's log rule module, an outcome rule, which counts how workloads end, by the job-manager.
// +kubebuilder:validation:Enum=metric;log;outcome
type AlertRuleType string

const (
	AlertRuleMetric  AlertRuleType = "metric"
	AlertRuleLog     AlertRuleType = "log"
	AlertRuleOutcome AlertRuleType = "outcome"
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
// +kubebuilder:validation:Enum=event;container;kernel
type LogRuleSource string

const (
	// LogRuleEvent counts Kubernetes events (the container_event table).
	LogRuleEvent LogRuleSource = "event"
	// LogRuleContainer counts container log lines.
	LogRuleContainer LogRuleSource = "container"
	// LogRuleKernel counts the kernel log lines of the nodes, per node.
	LogRuleKernel LogRuleSource = "kernel"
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
	LogRuleKernel:    {"message"},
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

// +kubebuilder:validation:XValidation:rule="has(self.metric) == (self.type == 'metric') && has(self.log) == (self.type == 'log') && has(self.outcome) == (self.type == 'outcome')",message="a rule has the block of its type, metric, log or outcome, and no other"
type AlertRuleSpec struct {
	Type AlertRuleType `json:"type"`
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Description string `json:"description,omitempty"`
	// Clusters are the data-plane clusters the rule runs on: a list of names, or a label selector, as in AddonSuite.
	Clusters SuiteClusterSelector `json:"clusters"`
	Severity AlertSeverity        `json:"severity"`
	// +optional
	Metric *MetricRule `json:"metric,omitempty"`
	// +optional
	Log *LogRule `json:"log,omitempty"`
	// +optional
	Outcome *OutcomeRule `json:"outcome,omitempty"`
	// Workloads limits a metric or an outcome rule to some types of workloads. The platform adds it to every workload_*
	// series of the expression, which has to have one.
	// +optional
	Workloads *RuleWorkloads `json:"workloads,omitempty"`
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
	// Disabled rules are not rendered into the data planes; their alerts stop.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
	// Overrides are local changes for some clusters. An upgrade of the chart does not touch them.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Overrides []AlertRuleOverride `json:"overrides,omitempty"`
}

// AlertRuleOverride changes a rule on some clusters. What it leaves out stays as the rule has it.
type AlertRuleOverride struct {
	// Clusters are the clusters it applies to, every selected one when empty.
	// +optional
	// +listType=set
	Clusters []string `json:"clusters,omitempty"`
	// +optional
	Disabled *bool `json:"disabled,omitempty"`
	// +optional
	Severity AlertSeverity `json:"severity,omitempty"`
	// For is a metric rule's.
	// +optional
	For *metav1.Duration `json:"for,omitempty"`
	// Threshold is a log or an outcome rule's.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Threshold *int32 `json:"threshold,omitempty"`
	// +optional
	// +listType=set
	Channels []string `json:"channels,omitempty"`
}

// OutcomeCause is why a workload ended, for an outcome rule: a cause of the platform's (FailureCause), or start_failed, a
// failure before any pod of it started.
// +kubebuilder:validation:Enum=start_failed;node_lost;node_shutdown;evicted;preempted
type OutcomeCause string

// OutcomeStartFailed is the cause of a workload that failed before any pod of it started.
const OutcomeStartFailed OutcomeCause = "start_failed"

// OutcomeRule raises an alert for each workspace in which, within Window, at least Threshold workloads ended for one of
// Causes, and more than Ratio of those that ended.
type OutcomeRule struct {
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Causes []OutcomeCause `json:"causes"`
	// Window is at most 24 hours. What ended before the job-manager last started is not counted.
	Window metav1.Duration `json:"window"`
	// +kubebuilder:validation:Minimum=1
	Threshold int32 `json:"threshold"`
	// Ratio, from 0 to 1, is a decimal in a string, for example "0.5"; without it the share does not matter.
	// +optional
	// +kubebuilder:validation:Pattern=`^(0(\.[0-9]{1,4})?|1(\.0{1,4})?)$`
	Ratio string `json:"ratio,omitempty"`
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
	// workspace managers for an alert about a workload; the default channels when left out.
	// +optional
	// +listType=set
	Channels []string `json:"channels,omitempty"`
	// DefaultChannels is whether the default channels are told when Channels names none: true when left out. A rule for
	// the owners only says false.
	// +optional
	DefaultChannels *bool `json:"defaultChannels,omitempty"`
	// Template is the NotificationTemplate used instead of each channel's own. Every channel of the rule must be of
	// the template's channel type.
	// +optional
	Template string `json:"template,omitempty"`
	// Owners is whether the owner of the workload an alert is about, or the managers of its workspace, are told besides
	// the channels: true when left out.
	// +optional
	Owners *bool `json:"owners,omitempty"`
}

// TellsOwners reports whether the owners are told: unless the rule says no.
func (n *AlertNotification) TellsOwners() bool { return n == nil || n.Owners == nil || *n.Owners }

// UsesDefaultChannels reports whether the default channels are told: the rule names none and does not say no.
func (n *AlertNotification) UsesDefaultChannels() bool {
	return n == nil || len(n.Channels) == 0 && (n.DefaultChannels == nil || *n.DefaultChannels)
}

// SendsTo reports whether the rule names a channel, on some cluster at least.
func (r *AlertRule) SendsTo(channel string) bool {
	if n := r.Spec.Notification; n != nil && slices.Contains(n.Channels, channel) {
		return true
	}
	return slices.ContainsFunc(r.Spec.Overrides, func(o AlertRuleOverride) bool { return slices.Contains(o.Channels, channel) })
}

// SelectsCluster reports whether the rule applies to a cluster that is not being deleted.
func (r *AlertRule) SelectsCluster(cluster *Cluster) bool {
	return r.Spec.Clusters.selectsLive(cluster)
}

// selectsLive reports whether a selector picks a cluster, which one that is being deleted never is.
func (s *SuiteClusterSelector) selectsLive(cluster *Cluster) bool {
	if !cluster.DeletionTimestamp.IsZero() || cluster.IsInDeletion() {
		return false
	}
	ok, err := s.Selects(cluster.Name, cluster.Labels)
	return err == nil && ok
}

// SpecFor is the rule as it is on cluster, with the overrides for it applied in order.
func (r *AlertRule) SpecFor(cluster string) *AlertRuleSpec {
	spec := r.Spec.DeepCopy()
	for i := range r.Spec.Overrides {
		o := &r.Spec.Overrides[i]
		if len(o.Clusters) > 0 && !slices.Contains(o.Clusters, cluster) {
			continue
		}
		if o.Disabled != nil {
			spec.Disabled = *o.Disabled
		}
		if o.Severity != "" {
			spec.Severity = o.Severity
		}
		if o.For != nil && spec.Metric != nil {
			spec.Metric.For = o.For.DeepCopy()
		}
		if o.Threshold != nil {
			switch {
			case spec.Log != nil:
				spec.Log.Threshold = *o.Threshold
			case spec.Outcome != nil:
				spec.Outcome.Threshold = *o.Threshold
			}
		}
		if len(o.Channels) > 0 {
			if spec.Notification == nil {
				spec.Notification = &AlertNotification{}
			}
			spec.Notification.Channels = slices.Clone(o.Channels)
		}
	}
	return spec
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
	// HasData is whether the metrics store of the cluster has a series of the rule's metrics; left out while it is not
	// known, as for a rule without a metric.
	// +optional
	HasData *bool `json:"hasData,omitempty"`
	// Message says why the rule is not synced.
	// +optional
	Message string `json:"message,omitempty"`
}

func init() {
	SchemeBuilder.Register(&AlertRule{}, &AlertRuleList{})
}

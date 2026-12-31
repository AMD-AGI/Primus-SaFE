/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	FaultRuleKind = "FaultRule"

	// FaultRuleFinalizer holds a rule until what it rendered is removed from every data plane.
	FaultRuleFinalizer = PrimusSafeDomain + "faultrule.finalizer"
	// FaultSourceLabel is the label, on the alerts a FaultRule's metric and log signals raise on the data plane, that
	// names the signal. Such an alert is a signal of a fault and is not sent on its own.
	FaultSourceLabel = "fault_source"
	// BuiltinRuleLabel set to "true" marks a rule the chart installs: only its overrides are changed by hand.
	BuiltinRuleLabel = PrimusSafePrefix + "builtin"

	// MaxFaultRuleSources is how many signals a rule may have.
	MaxFaultRuleSources = 5
	// RecoverNever, as recoverAfter, keeps a fault open until a person stops it.
	RecoverNever = "never"
	// DefaultRecoverAfter is how long every signal must be gone before a fault ends, when the rule does not say.
	DefaultRecoverAfter = 5 * time.Minute

	// NodeConditionGPUMissing is the condition, judged by the resource-manager, of a node with fewer usable GPUs than
	// its flavor has. It is not one of Kubernetes' conditions.
	NodeConditionGPUMissing = "GPUMissing"
)

// FaultSubjectKind is the kind of object a rule's faults are about.
// +kubebuilder:validation:Enum=Node;Workload
type FaultSubjectKind string

const (
	FaultSubjectNode     FaultSubjectKind = "Node"
	FaultSubjectWorkload FaultSubjectKind = "Workload"
)

// FaultAction is what the platform does when a signal holds.
// +kubebuilder:validation:Enum=isolate
type FaultAction string

// FaultActionIsolate keeps new workloads off the node. The running ones are not affected.
const FaultActionIsolate FaultAction = "isolate"

// FailureCause is why the platform ended a workload.
// +kubebuilder:validation:Enum=node_lost;node_shutdown;evicted;preempted
type FailureCause string

const (
	FailureNodeLost     FailureCause = "node_lost"
	FailureNodeShutdown FailureCause = "node_shutdown"
	FailureEvicted      FailureCause = "evicted"
	FailurePreempted    FailureCause = "preempted"
)

// +kubebuilder:rbac:groups=amd.com,resources=faultrules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=faultrules/status,verbs=get;update;patch
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-faultrule,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=faultrules,verbs=create;update,versions=v1,name=vfaultrule.kb.io,admissionReviewVersions={v1,v1beta1}

// FaultRule says when something is broken, and what the platform does about it: its signals make one Fault per object,
// which is recorded, notified and, for a signal that asks for it, isolates the node. A rule that only asks a person to
// look is an AlertRule. Metric and log signals are judged on the data planes the selector picks, node conditions by the
// resource-manager and failure causes by the job-manager.
// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Subject",type=string,JSONPath=`.spec.subject.kind`
// +kubebuilder:printcolumn:name="Severity",type=string,JSONPath=`.spec.severity`
// +kubebuilder:printcolumn:name="Disabled",type=boolean,JSONPath=`.spec.disabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 45 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the rule name must be a DNS label of at most 45 characters, since the node's taint and the rules on the data plane are named after it"
type FaultRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FaultRuleSpec   `json:"spec,omitempty"`
	Status FaultRuleStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// FaultRuleList contains a list of FaultRule.
type FaultRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FaultRule `json:"items"`
}

type FaultRuleSpec struct {
	// +optional
	// +kubebuilder:validation:MaxLength=512
	Description string `json:"description,omitempty"`
	// Disabled rules judge nothing; their open faults end.
	// +optional
	Disabled bool          `json:"disabled,omitempty"`
	Severity AlertSeverity `json:"severity"`
	// Clusters are the clusters the rule applies to: a list of names, or a label selector, as in AlertRule.
	Clusters SuiteClusterSelector `json:"clusters"`
	Subject  FaultRuleSubject     `json:"subject"`
	// Workloads limits a rule about workloads to some types of them.
	// +optional
	Workloads *RuleWorkloads `json:"workloads,omitempty"`
	// Sources are the signals. Any one that holds makes the fault, and each says for itself whether to isolate.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=5
	// +listType=map
	// +listMapKey=name
	Sources []FaultSource `json:"sources"`
	// RecoverAfter is how long every signal must be gone before the fault ends, 5m when left out; never keeps it open
	// until a person stops it.
	// +optional
	RecoverAfter string `json:"recoverAfter,omitempty"`
	// +optional
	Notification *FaultNotification `json:"notification,omitempty"`
	// ID names the node's taint, the rule's name when left out. The rules for Kubernetes' node conditions keep the IDs
	// from before there were rules, so the taints keep their names. No two rules share one.
	// +optional
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?$`
	ID string `json:"id,omitempty"`
	// Overrides are local changes for some clusters. An upgrade of the chart does not touch them.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Overrides []FaultRuleOverride `json:"overrides,omitempty"`
}

type FaultRuleSubject struct {
	Kind FaultSubjectKind `json:"kind"`
}

// RuleWorkloads selects workloads by type: those of any scope or kind named. The type is that of the topmost workload.
type RuleWorkloads struct {
	// +optional
	// +listType=set
	Scopes []WorkspaceScope `json:"scopes,omitempty"`
	// +optional
	// +listType=set
	Kinds []string `json:"kinds,omitempty"`
}

// FaultSource is a signal of a rule: one of metric, log, nodeCondition and failureCause.
// +kubebuilder:validation:XValidation:rule="[has(self.metric), has(self.log), has(self.nodeCondition), has(self.failureCause)].filter(x, x).size() == 1",message="a source has exactly one of metric, log, nodeCondition and failureCause"
type FaultSource struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=32
	Name string `json:"name"`
	// +optional
	Metric *MetricRule `json:"metric,omitempty"`
	// +optional
	Log *LogRule `json:"log,omitempty"`
	// +optional
	NodeCondition *NodeConditionSource `json:"nodeCondition,omitempty"`
	// +optional
	FailureCause *FailureCauseSource `json:"failureCause,omitempty"`
	// Action is what the platform does while the signal holds; without one the fault is only recorded and notified.
	// +optional
	Action FaultAction `json:"action,omitempty"`
	// Observe records what the action would have done and does not do it.
	// +optional
	Observe bool `json:"observe,omitempty"`
}

// NodeConditionSource holds while a node has a condition: one of Kubernetes' by type and status, a check of the
// node-agent by its ID, or GPUMissing.
// +kubebuilder:validation:XValidation:rule="has(self.type) != has(self.check)",message="a nodeCondition has either type or check"
type NodeConditionSource struct {
	// +optional
	// +kubebuilder:validation:Enum=Ready;DiskPressure;MemoryPressure;PIDPressure;NetworkUnavailable;GPUMissing
	Type string `json:"type,omitempty"`
	// Status are the statuses of the condition that count. GPUMissing has none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=True;False;Unknown
	Status []string `json:"status,omitempty"`
	// Check is the ID of a check of the node-agent, for example 009.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]{3}$`
	Check string `json:"check,omitempty"`
	// For is how long the condition must hold.
	// +optional
	For *metav1.Duration `json:"for,omitempty"`
}

// FailureCauseSource holds for a workload the platform ended for one of the causes.
type FailureCauseSource struct {
	// +kubebuilder:validation:MinItems=1
	// +listType=set
	Causes []FailureCause `json:"causes"`
}

// FaultNotification says who is told of a rule's faults.
type FaultNotification struct {
	// Channels are the NotificationChannels; the default channels when left out.
	// +optional
	// +listType=set
	Channels []string `json:"channels,omitempty"`
	// DefaultChannels is as in AlertRule: false for a rule whose faults only the owners are told of.
	// +optional
	DefaultChannels *bool `json:"defaultChannels,omitempty"`
	// Template is the NotificationTemplate used instead of each channel's own, as in AlertRule.
	// +optional
	Template string `json:"template,omitempty"`
	// Owners tells the owners of the affected workloads too.
	// +optional
	Owners bool `json:"owners,omitempty"`
	// After is how long a fault must last before anyone is told.
	// +optional
	After *metav1.Duration `json:"after,omitempty"`
	// Silent tells nobody, for a fault that is only recorded and handled.
	// +optional
	Silent bool `json:"silent,omitempty"`
}

// FaultRuleOverride changes a rule on some clusters. What it leaves out stays as the rule has it.
type FaultRuleOverride struct {
	// Clusters are the clusters it applies to, every selected one when empty.
	// +optional
	// +listType=set
	Clusters []string `json:"clusters,omitempty"`
	// +optional
	Disabled *bool `json:"disabled,omitempty"`
	// +optional
	Severity AlertSeverity `json:"severity,omitempty"`
	// +optional
	RecoverAfter string `json:"recoverAfter,omitempty"`
	// +optional
	// +listType=set
	Channels []string `json:"channels,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Sources []FaultSourceOverride `json:"sources,omitempty"`
}

// FaultSourceOverride changes the signal of its name.
type FaultSourceOverride struct {
	Name string `json:"name"`
	// +optional
	Observe *bool `json:"observe,omitempty"`
	// For is that of a metric or of a node condition.
	// +optional
	For *metav1.Duration `json:"for,omitempty"`
	// Threshold is that of a log signal.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Threshold *int32 `json:"threshold,omitempty"`
}

type FaultRuleStatus struct {
	// Clusters is the result of rendering the metric and log signals into each selected cluster; empty for a rule
	// without any.
	// +optional
	// +listType=map
	// +listMapKey=name
	Clusters []AlertRuleClusterStatus `json:"clusters,omitempty"`
	// ObservedGeneration is the generation the status was written for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// SignalsWithoutSubject is how many signals make no Fault, because they name no node or workload SaFE knows.
	// +optional
	SignalsWithoutSubject int32 `json:"signalsWithoutSubject,omitempty"`
	// FaultsNotRecorded is how many Faults are left out because the rule has as many open ones on a cluster as it may.
	// +optional
	FaultsNotRecorded int32 `json:"faultsNotRecorded,omitempty"`
}

// RuleID is what the rule's faults and the taint of their node are named after.
func (r *FaultRule) RuleID() string {
	if r.Spec.ID != "" {
		return r.Spec.ID
	}
	return r.Name
}

// SpecFor is the rule as it is on cluster, with the overrides for it applied in order.
func (r *FaultRule) SpecFor(cluster string) *FaultRuleSpec {
	spec := r.Spec.DeepCopy()
	for i := range r.Spec.Overrides {
		o := &r.Spec.Overrides[i]
		if len(o.Clusters) == 0 || slices.Contains(o.Clusters, cluster) {
			o.applyTo(spec)
		}
	}
	return spec
}

func (o *FaultRuleOverride) applyTo(spec *FaultRuleSpec) {
	if o.Disabled != nil {
		spec.Disabled = *o.Disabled
	}
	if o.Severity != "" {
		spec.Severity = o.Severity
	}
	if o.RecoverAfter != "" {
		spec.RecoverAfter = o.RecoverAfter
	}
	if len(o.Channels) > 0 {
		if spec.Notification == nil {
			spec.Notification = &FaultNotification{}
		}
		spec.Notification.Channels = slices.Clone(o.Channels)
	}
	for _, so := range o.Sources {
		i := slices.IndexFunc(spec.Sources, func(s FaultSource) bool { return s.Name == so.Name })
		if i < 0 {
			continue
		}
		s := &spec.Sources[i]
		if so.Observe != nil {
			s.Observe = *so.Observe
		}
		if so.For != nil {
			switch {
			case s.Metric != nil:
				s.Metric.For = so.For.DeepCopy()
			case s.NodeCondition != nil:
				s.NodeCondition.For = so.For.DeepCopy()
			}
		}
		if so.Threshold != nil && s.Log != nil {
			s.Log.Threshold = *so.Threshold
		}
	}
}

// UsesDefaultChannels reports whether the default channels are told: the rule names none and does not say no.
func (n *FaultNotification) UsesDefaultChannels() bool {
	return len(n.Channels) == 0 && (n.DefaultChannels == nil || *n.DefaultChannels)
}

// SendsTo reports whether the rule names a channel, on some cluster at least.
func (r *FaultRule) SendsTo(channel string) bool {
	if n := r.Spec.Notification; n != nil && slices.Contains(n.Channels, channel) {
		return true
	}
	return slices.ContainsFunc(r.Spec.Overrides, func(o FaultRuleOverride) bool { return slices.Contains(o.Channels, channel) })
}

// SelectsCluster reports whether the rule applies to a cluster that is not being deleted.
func (r *FaultRule) SelectsCluster(cluster *Cluster) bool {
	return r.Spec.Clusters.selectsLive(cluster)
}

// Source is the signal of a name, nil when the rule has none of it.
func (s *FaultRuleSpec) Source(name string) *FaultSource {
	for i := range s.Sources {
		if s.Sources[i].Name == name {
			return &s.Sources[i]
		}
	}
	return nil
}

// HasRendered reports whether a signal is judged on the data plane, so that the rule is rendered there.
func (s *FaultRuleSpec) HasRendered() bool {
	return slices.ContainsFunc(s.Sources, func(x FaultSource) bool { return x.Metric != nil || x.Log != nil })
}

// RecoverWait is how long every signal must be gone before a fault of the rule ends, and whether it ends on its own at
// all. A value that does not parse, which the webhook refuses, is the default.
func (s *FaultRuleSpec) RecoverWait() (time.Duration, bool) {
	if s.RecoverAfter == RecoverNever {
		return 0, false
	}
	if d, err := time.ParseDuration(s.RecoverAfter); err == nil && d >= 0 {
		return d, true
	}
	return DefaultRecoverAfter, true
}

// Kind is the kind of the signal, as a Fault records it.
func (s *FaultSource) Kind() string {
	switch {
	case s.Metric != nil:
		return FaultSignalMetric
	case s.Log != nil:
		return FaultSignalLog
	case s.NodeCondition != nil:
		return FaultSignalNodeCondition
	default:
		return FaultSignalFailureCause
	}
}

// IsKubernetes reports whether the condition is one of Kubernetes' own.
func (c *NodeConditionSource) IsKubernetes() bool {
	return c != nil && c.Type != "" && c.Type != NodeConditionGPUMissing
}

// Wants is the action the signal asks for now: none while it is only observed.
func (s *FaultSource) Wants() FaultAction {
	if s.Observe {
		return ""
	}
	return s.Action
}

func init() {
	SchemeBuilder.Register(&FaultRule{}, &FaultRuleList{})
}

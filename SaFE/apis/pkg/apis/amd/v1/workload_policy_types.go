/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	WorkloadPolicyKind       = "WorkloadPolicy"
	WorkloadPolicyConfigKind = "WorkloadPolicyConfig"

	// WorkloadPolicyMigratedAtAnnotation marks a workspace WorkloadPolicyConfig. The value is
	// "<phase>:<RFC3339 time>". From phase a the workspace's legacy low utilization and idle time
	// fields are no longer read; from phase b neither are its Qos and the users' ceilings.
	WorkloadPolicyMigratedAtAnnotation = PrimusSafePrefix + "workload-policy.migrated-at"
	WorkloadPolicyMigratedPhaseA       = "a"
	WorkloadPolicyMigratedPhaseB       = "b"

	// WorkloadLowUtilPolicyAnnotation records, as JSON, the low utilization policy a workload was
	// last judged under and where it came from. The owner's notice and other readers use this
	// record instead of resolving the policy again.
	WorkloadLowUtilPolicyAnnotation = "primus-safe.amd.com/low-util-policy"

	// NoLimit is a numeric rule that always passes.
	NoLimit = -1
	// NoLimitStr is a quantity or duration rule that always passes.
	NoLimitStr = "-1"
)

// +kubebuilder:validation:Enum=Cluster;Workspace
type WorkloadPolicyTargetKind string

const (
	WorkloadPolicyTargetCluster   WorkloadPolicyTargetKind = "Cluster"
	WorkloadPolicyTargetWorkspace WorkloadPolicyTargetKind = "Workspace"
)

// PolicyRules is a set of rules. Each rule is evaluated on its own, and a policy that does not
// set a rule takes no part in evaluating it.
type PolicyRules struct {
	// Low utilization reclaim. {disabled: true} always passes.
	LowUtilization *LowUtilizationPolicy `json:"lowUtilization,omitempty"`
	// Sandbox idle timeout as a duration of at least 1m, e.g. 2h. "-1" means no idle timeout.
	IdleTime string `json:"idleTime,omitempty"`
	// Timeout ceiling in seconds, 60 to 2592000. -1 always passes.
	MaxRuntime *int `json:"maxRuntime,omitempty"`
	// Ceiling of one user, summed over the user's workloads in the workspace. Each field is a
	// quantity, or "-1" which always passes.
	MaxResources *ResourceCap `json:"maxResources,omitempty"`
	// Ceiling of one team, summed over all members' workloads in the workspace. Only for a policy
	// bound under allOf.teams.
	TeamMaxResources *ResourceCap `json:"teamMaxResources,omitempty"`
}

type WorkloadPolicySpec struct {
	// The workload kinds the rules apply to, e.g. PyTorchJob, Sandbox. Empty means every kind.
	// +kubebuilder:validation:MaxItems=17
	// +listType=set
	WorkloadKinds []string    `json:"workloadKinds,omitempty"`
	Rules         PolicyRules `json:"rules"`
}

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=workloadpolicies,singular=workloadpolicy
// +kubebuilder:printcolumn:name="Kinds",type=string,JSONPath=`.spec.workloadKinds`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:rbac:groups=amd.com,resources=workloadpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-workloadpolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=workloadpolicies,verbs=create;update;delete,versions=v1,name=vworkloadpolicy.kb.io,admissionReviewVersions={v1,v1beta1}

// WorkloadPolicy is a reusable set of workload rules. A WorkloadPolicyConfig binds it to the
// members of a cluster or workspace.
type WorkloadPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec WorkloadPolicySpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// WorkloadPolicyList is a list of WorkloadPolicy.
type WorkloadPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkloadPolicy `json:"items"`
}

// WorkloadPolicyTarget is the cluster or workspace a config applies to.
type WorkloadPolicyTarget struct {
	Kind WorkloadPolicyTargetKind `json:"kind"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// PolicyBindings lists WorkloadPolicy names per level.
type PolicyBindings struct {
	// Policies that match every member.
	// +kubebuilder:validation:MaxItems=32
	Default []string `json:"default,omitempty"`
	// Workspace only. Policies that match the members of a team, keyed by team id.
	// +kubebuilder:validation:MaxProperties=100
	Teams map[string][]string `json:"teams,omitempty"`
	// Workspace only. Policies that match one user, keyed by user id.
	// +kubebuilder:validation:MaxProperties=500
	Users map[string][]string `json:"users,omitempty"`
}

type WorkloadPolicyConfigSpec struct {
	// The object name must be <lowercase kind>-<name>.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="target is immutable"
	Target WorkloadPolicyTarget `json:"target"`
	// Every matched policy that sets a rule must pass it, unless a matched policy in oneOf that
	// sets the rule passes.
	AllOf *PolicyBindings `json:"allOf,omitempty"`
	// Passing any one matched policy that sets a rule passes the rule.
	OneOf *PolicyBindings `json:"oneOf,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=workloadpolicyconfigs,singular=workloadpolicyconfig
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target.kind`
// +kubebuilder:printcolumn:name="Name",type=string,JSONPath=`.spec.target.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:rbac:groups=amd.com,resources=workloadpolicyconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-workloadpolicyconfig,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=workloadpolicyconfigs,verbs=create;update,versions=v1,name=mworkloadpolicyconfig.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-workloadpolicyconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=workloadpolicyconfigs,verbs=create;update,versions=v1,name=vworkloadpolicyconfig.kb.io,admissionReviewVersions={v1,v1beta1}

// WorkloadPolicyConfig binds WorkloadPolicies to the members of one cluster or workspace. A
// workspace without its own config uses the config of its cluster.
type WorkloadPolicyConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec WorkloadPolicyConfigSpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// WorkloadPolicyConfigList is a list of WorkloadPolicyConfig.
type WorkloadPolicyConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkloadPolicyConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WorkloadPolicy{}, &WorkloadPolicyList{},
		&WorkloadPolicyConfig{}, &WorkloadPolicyConfigList{})
}

// WorkloadPolicyConfigName returns the object name of the config of a target.
func WorkloadPolicyConfigName(kind WorkloadPolicyTargetKind, name string) string {
	return strings.ToLower(string(kind)) + "-" + name
}

// MigratedPhase returns the phase recorded by WorkloadPolicyMigratedAtAnnotation, or "".
func (c *WorkloadPolicyConfig) MigratedPhase() string {
	if c == nil {
		return ""
	}
	phase, _, ok := strings.Cut(GetAnnotation(c, WorkloadPolicyMigratedAtAnnotation), ":")
	if !ok {
		return ""
	}
	return phase
}

// PolicyNames returns every policy name the bindings reference, in order and without repeats.
func (b *PolicyBindings) PolicyNames() []string {
	if b == nil {
		return nil
	}
	seen := map[string]bool{}
	var names []string
	add := func(list []string) {
		for _, n := range list {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	add(b.Default)
	for _, k := range sortedKeys(b.Teams) {
		add(b.Teams[k])
	}
	for _, k := range sortedKeys(b.Users) {
		add(b.Users[k])
	}
	return names
}

// References reports whether the config binds the named policy anywhere.
func (c *WorkloadPolicyConfig) References(policy string) bool {
	for _, b := range []*PolicyBindings{c.Spec.AllOf, c.Spec.OneOf} {
		for _, n := range b.PolicyNames() {
			if n == policy {
				return true
			}
		}
	}
	return false
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

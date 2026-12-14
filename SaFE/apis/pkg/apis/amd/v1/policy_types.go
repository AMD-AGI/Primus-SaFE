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
	PolicyKind       = "Policy"
	PolicyConfigKind = "PolicyConfig"

	// PolicyMigratedAtAnnotation marks a workspace PolicyConfig. The value is
	// "<phase>:<RFC3339 time>". From phase a the workspace's legacy low utilization and idle time
	// fields are no longer read; from phase b neither are its Qos and the users' ceilings.
	PolicyMigratedAtAnnotation = PrimusSafePrefix + "policy.migrated-at"
	PolicyMigratedPhaseA       = "a"
	PolicyMigratedPhaseB       = "b"
	// PolicyRuntimeMigratedAtAnnotation marks a workspace PolicyConfig that holds the workspace's
	// timeout ceilings, with the RFC3339 time of the migration. From then on its Qos maxRuntime
	// is no longer read.
	PolicyRuntimeMigratedAtAnnotation = PrimusSafePrefix + "policy.runtime-migrated-at"
	// PolicyMembersChangedAtAnnotation records, on a workspace PolicyConfig, the RFC3339 time the
	// apiserver last changed a member's policies, so the config's resourceVersion moves even when
	// only the member's personal policies change.
	PolicyMembersChangedAtAnnotation = PrimusSafePrefix + "policy.members-changed-at"

	// WorkloadLowUtilPolicyAnnotation records, as JSON, the low utilization policy a workload was
	// last judged under and where it came from. The owner's notice and other readers use this
	// record instead of resolving the policy again.
	WorkloadLowUtilPolicyAnnotation = "primus-safe.amd.com/low-util-policy"

	// The labels of a Policy. The apiserver writes PolicyTypeLabel and PolicyTierNameLabel from the
	// spec, and the owner labels PolicyWorkspaceLabel and PolicyUserLabel; they only serve filtering.
	PolicyTypeLabel               = "primus-safe.amd.com/policy-type"
	PolicyTierNameLabel           = "primus-safe.amd.com/tier-name"
	PolicyTierOrderLabel          = "primus-safe.amd.com/tier-order"
	PolicyTierClusterLabel        = "primus-safe.amd.com/tier-cluster"
	PolicyPrivilegeGrantableLabel = "primus-safe.amd.com/privilege-grantable"
	PolicyWorkspaceLabel          = "primus-safe.amd.com/policy-workspace"
	PolicyUserLabel               = "primus-safe.amd.com/policy-user"
	// PolicyDisplayNameAnnotation is the name shown for a Policy; it may hold spaces.
	PolicyDisplayNameAnnotation = "primus-safe.amd.com/display-name"
	// PolicyTierGenerationAnnotation records, on a personal policy, the generation of the tier it
	// was created from or last aligned with.
	PolicyTierGenerationAnnotation = "primus-safe.amd.com/tier-generation"
	// PolicyTeamCountedAnnotation marks, with "true", a personal policy a workspace manager set: its
	// values still count against the totals of the user's teams.
	PolicyTeamCountedAnnotation = "primus-safe.amd.com/team-counted"

	// The values of PolicyTypeLabel.
	PolicyTypeTier      = "tier"
	PolicyTypePersonal  = "personal"
	PolicyTypePrivilege = "privilege"
	PolicyTypeMigrated  = "migrated"
	// PolicyGrantableWorkspaceAdmin is the value of PolicyPrivilegeGrantableLabel on a privilege a
	// workspace manager may grant to the members of the workspace.
	PolicyGrantableWorkspaceAdmin = "workspace-admin"

	// NoLimit is a numeric rule that always passes.
	NoLimit = -1
	// NoLimitStr is a quantity or duration rule that always passes.
	NoLimitStr = "-1"
)

// +kubebuilder:validation:Enum=Cluster;Workspace
type PolicyTargetKind string

const (
	PolicyTargetCluster   PolicyTargetKind = "Cluster"
	PolicyTargetWorkspace PolicyTargetKind = "Workspace"
)

// PolicyRules is a set of rules. Each rule is evaluated on its own, and a policy that does not
// set a rule takes no part in evaluating it.
type PolicyRules struct {
	// Low utilization reclaim. {disabled: true} always passes.
	LowUtilization *LowUtilizationPolicy `json:"lowUtilization,omitempty"`
	// Sandbox idle timeout as a duration of at least 1m, e.g. 2h. "-1" means no idle timeout.
	IdleTime string `json:"idleTime,omitempty"`
	// Timeout ceiling in seconds keyed by workspace scope (Authoring, CICD, Infer, Ray, Sandbox,
	// Train), each 60 to 2592000 or -1 which always passes. A scope without an entry is not set.
	// Accepted once workload.policy_max_runtime_enable is on.
	// +kubebuilder:validation:MaxProperties=6
	MaxRuntime map[string]int `json:"maxRuntime,omitempty"`
	// Ceiling of the nodes one workload takes, at least 1. The nodes are counted by packing the
	// workload's pods onto nodes of the workspace's node flavor.
	WorkloadMaxNodes *int `json:"workloadMaxNodes,omitempty"`
	// Ceiling of one user, summed over the user's workloads in the workspace. Each field is a
	// quantity, or "-1" which always passes.
	MaxResources *ResourceCap `json:"maxResources,omitempty"`
	// Ceiling of one team, summed over all members' workloads in the workspace. Only for a policy
	// bound under allOf.teams.
	TeamMaxResources *ResourceCap `json:"teamMaxResources,omitempty"`
}

// PolicyTier makes a policy a tier: a reusable set of the rules of one person, bound at
// allOf.default, allOf.teams or oneOf.users.
type PolicyTier struct {
	// The tier name. A personal policy holds the name of the tier it is based on, or "" for none.
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// Marks the personal policy of one user in one workspace. Only the platform writes it, and it
	// may only be bound at oneOf.users.
	Personal bool `json:"personal,omitempty"`
}

// PolicyPrivilege makes a policy a privilege of a person, bound at oneOf.users. It may only
// relax lowUtilization, idleTime and maxRuntime.
type PolicyPrivilege struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.tier) && has(self.privilege))",message="tier and privilege are mutually exclusive"
type PolicySpec struct {
	// The workload kinds the rules apply to, e.g. PyTorchJob, Sandbox. Empty means every kind.
	// +kubebuilder:validation:MaxItems=17
	// +listType=set
	WorkloadKinds []string    `json:"workloadKinds,omitempty"`
	Rules         PolicyRules `json:"rules"`
	// Set on a tier.
	Tier *PolicyTier `json:"tier,omitempty"`
	// Set on a privilege.
	Privilege *PolicyPrivilege `json:"privilege,omitempty"`
}

// IsTier reports whether the policy is a tier, personal or shared.
func (p *Policy) IsTier() bool {
	return p != nil && p.Spec.Tier != nil
}

// IsSharedTier reports whether the policy is a tier that is not the personal policy of a user.
func (p *Policy) IsSharedTier() bool {
	return p.IsTier() && !p.Spec.Tier.Personal
}

// IsPersonal reports whether the policy is the personal policy of a user.
func (p *Policy) IsPersonal() bool {
	return p.IsTier() && p.Spec.Tier.Personal
}

// IsPrivilege reports whether the policy is a privilege.
func (p *Policy) IsPrivilege() bool {
	return p != nil && p.Spec.Privilege != nil
}

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=policies,singular=policy
// +kubebuilder:printcolumn:name="Kinds",type=string,JSONPath=`.spec.workloadKinds`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:rbac:groups=amd.com,resources=policies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-policy,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=policies,verbs=create;update;delete,versions=v1,name=vpolicy.kb.io,admissionReviewVersions={v1,v1beta1}

// Policy is a reusable set of workload rules. A PolicyConfig binds it to the
// members of a cluster or workspace.
type Policy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec PolicySpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// PolicyList is a list of Policy.
type PolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Policy `json:"items"`
}

// PolicyTarget is the cluster or workspace a config applies to.
type PolicyTarget struct {
	Kind PolicyTargetKind `json:"kind"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// PolicyBindings lists Policy names per level.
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

type PolicyConfigSpec struct {
	// The object name must be <lowercase kind>-<name>.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="target is immutable"
	Target PolicyTarget `json:"target"`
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
// +kubebuilder:resource:scope=Cluster,path=policyconfigs,singular=policyconfig
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.target.kind`
// +kubebuilder:printcolumn:name="Name",type=string,JSONPath=`.spec.target.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:rbac:groups=amd.com,resources=policyconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-policyconfig,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=policyconfigs,verbs=create;update,versions=v1,name=mpolicyconfig.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-policyconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=policyconfigs,verbs=create;update,versions=v1,name=vpolicyconfig.kb.io,admissionReviewVersions={v1,v1beta1}

// PolicyConfig binds Policies to the members of one cluster or workspace. A
// workspace without its own config uses the config of its cluster.
type PolicyConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec PolicyConfigSpec `json:"spec,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// PolicyConfigList is a list of PolicyConfig.
type PolicyConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PolicyConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Policy{}, &PolicyList{},
		&PolicyConfig{}, &PolicyConfigList{})
}

// PolicyConfigName returns the object name of the config of a target.
func PolicyConfigName(kind PolicyTargetKind, name string) string {
	return strings.ToLower(string(kind)) + "-" + name
}

// MigratedPhase returns the phase recorded by PolicyMigratedAtAnnotation, or "".
func (c *PolicyConfig) MigratedPhase() string {
	if c == nil {
		return ""
	}
	phase, _, ok := strings.Cut(GetAnnotation(c, PolicyMigratedAtAnnotation), ":")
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
func (c *PolicyConfig) References(policy string) bool {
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

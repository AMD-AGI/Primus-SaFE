/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package migrate converts between the legacy workspace fields and Policies bound by a
// PolicyConfig.
package migrate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// MigratedPolicyPrefix starts the names of the policies the migration creates.
const MigratedPolicyPrefix = "migrated-"

var scopes = []v1.WorkspaceScope{v1.AuthoringScope, v1.CICDScope, v1.InferScope, v1.RayScope, v1.SandboxScope, v1.TrainScope}

// PhaseA returns the policies that hold the workspace's legacy low utilization and idle time,
// one per scope and rule, in the order to bind them under allOf.default. A policy is named by
// its content, so the same content is one policy across workspaces. Values that never applied
// are returned as notes.
func PhaseA(ws *v1.Workspace) ([]*v1.Policy, []string) {
	var policies []*v1.Policy
	var notes []string
	for _, scope := range sortedScopes(ws.Spec.LowUtilization) {
		kinds := policy.KindsOfScope(scope)
		if len(kinds) == 0 {
			notes = append(notes, fmt.Sprintf("lowUtilization[%s]: unknown scope, skipped", scope))
			continue
		}
		lu := NormalizeLowUtil(ws.Spec.LowUtilization[scope])
		policies = append(policies, NewPolicy(policy.RuleLowUtilization, kinds, v1.PolicyRules{LowUtilization: &lu}))
	}
	for _, scope := range sortedScopes(ws.Spec.IdleTime) {
		value := ws.Spec.IdleTime[scope]
		if value == "" {
			continue
		}
		kinds := policy.RuleKindsOfScope(policy.RuleIdleTime, scope)
		if len(kinds) == 0 {
			notes = append(notes, fmt.Sprintf("idleTime[%s]=%s: idle time applies to Sandbox and PyTorchJob only, skipped", scope, value))
			continue
		}
		policies = append(policies, NewPolicy(policy.RuleIdleTime, kinds, v1.PolicyRules{IdleTime: value}))
	}
	return policies, notes
}

// PhaseARuntime returns the policy that holds a workspace's Qos maxRuntime, keyed by scope like the
// Qos, to bind under allOf.default, named by content like PhaseA's. A value the Qos API
// accepted outside the range of a policy is moved to the nearest one that keeps every timeout
// allowed before: below the minimum to the minimum, above the maximum to no ceiling. The users'
// own ceilings in the workspace are no longer supported; they are returned apart from the notes.
func PhaseARuntime(qos *v1.Qos, users []v1.User, workspace string) ([]*v1.Policy, []string, []string) {
	var policies []*v1.Policy
	var personal, notes []string
	if qos != nil {
		var runtime map[string]int
		runtime, notes = RuntimeOfQos(qos.Spec.MaxRuntime)
		if len(runtime) > 0 {
			policies = append(policies, NewPolicy(policy.RuleMaxRuntime, nil, v1.PolicyRules{MaxRuntime: runtime}))
		}
	}
	for i := range users {
		if users[i].Spec.Qos == nil {
			continue
		}
		own := users[i].Spec.Qos.Workspaces[workspace].MaxRuntime
		for _, scope := range sortedKeys(own) {
			if own[scope] > 0 {
				personal = append(personal, fmt.Sprintf("user %s maxRuntime[%s]=%d", users[i].Name, scope, own[scope]))
			}
		}
	}
	return policies, personal, notes
}

// RuntimeOfQos returns the entries of a Qos maxRuntime that set a ceiling of a known scope, in the
// form of a policy's maxRuntime, nil for none. A value outside the range of a policy is moved to
// the nearest one that keeps every timeout allowed before: below the minimum to the minimum, above
// the maximum to no ceiling. What was skipped or moved is returned as notes.
func RuntimeOfQos(qos map[string]int) (map[string]int, []string) {
	var out map[string]int
	var notes []string
	for _, scope := range sortedKeys(qos) {
		seconds := qos[scope]
		if seconds <= 0 {
			continue
		}
		if len(policy.KindsOfScope(v1.WorkspaceScope(scope))) == 0 {
			notes = append(notes, fmt.Sprintf("maxRuntime[%s]: unknown scope, skipped", scope))
			continue
		}
		switch {
		case seconds < policy.MinMaxRuntime:
			notes = append(notes, fmt.Sprintf("maxRuntime[%s]=%d: below %d, raised to it", scope, seconds, policy.MinMaxRuntime))
			seconds = policy.MinMaxRuntime
		case seconds > policy.MaxMaxRuntime:
			notes = append(notes, fmt.Sprintf("maxRuntime[%s]=%d: above %d, no ceiling", scope, seconds, policy.MaxMaxRuntime))
			seconds = v1.NoLimit
		}
		if out == nil {
			out = map[string]int{}
		}
		out[scope] = seconds
	}
	return out, notes
}

// NewPolicy returns a policy named migrated-<rule>-<hash of kinds and rules>.
func NewPolicy(rule string, kinds []string, rules v1.PolicyRules) *v1.Policy {
	spec := v1.PolicySpec{WorkloadKinds: slices.Clone(kinds), Rules: rules}
	data, _ := json.Marshal(spec)
	sum := sha256.Sum256(data)
	return &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{
			Name: MigratedPolicyPrefix + strings.ToLower(rule) + "-" + hex.EncodeToString(sum[:])[:8],
		},
		Spec: spec,
	}
}

// NormalizeLowUtil turns the legacy single threshold and window into a rule.
func NormalizeLowUtil(lu v1.LowUtilizationPolicy) v1.LowUtilizationPolicy {
	out := *lu.DeepCopy()
	if len(out.Rules) == 0 && out.Window != "" {
		out.Rules = []v1.LowUtilizationRule{{Threshold: out.Threshold, Window: out.Window}}
	}
	out.Threshold, out.Window = 0, ""
	return out
}

// NewWorkspaceConfig returns the config of a workspace binding the named policies under
// allOf.default, owned by the workspace.
func NewWorkspaceConfig(ws *v1.Workspace, names []string) *v1.PolicyConfig {
	c := &v1.PolicyConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, ws.Name),
		},
		Spec: v1.PolicyConfigSpec{
			Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: ws.Name},
		},
	}
	AttachDefault(c, names...)
	SetOwner(c, ws, v1.WorkspaceKind)
	v1.SetLabel(c, v1.WorkspaceIdLabel, ws.Name)
	v1.SetLabel(c, v1.ClusterIdLabel, ws.Spec.Cluster)
	return c
}

// NewInheritingConfig returns a config for a workspace that has none, binding what the workspace
// falls back to now: the default bindings of its cluster's config, which may be nil. Later changes
// to the cluster config no longer reach the workspace.
func NewInheritingConfig(ws *v1.Workspace, cluster *v1.PolicyConfig) *v1.PolicyConfig {
	c := NewWorkspaceConfig(ws, nil)
	if cluster == nil {
		return c
	}
	if cluster.Spec.AllOf != nil {
		AttachDefault(c, cluster.Spec.AllOf.Default...)
	}
	if cluster.Spec.OneOf != nil && len(cluster.Spec.OneOf.Default) > 0 {
		c.Spec.OneOf = &v1.PolicyBindings{Default: slices.Clone(cluster.Spec.OneOf.Default)}
	}
	return c
}

// AttachDefault binds policies under allOf.default, keeping the ones already bound. It reports
// whether the config changed.
func AttachDefault(c *v1.PolicyConfig, names ...string) bool {
	changed := false
	for _, name := range names {
		if c.Spec.AllOf == nil {
			c.Spec.AllOf = &v1.PolicyBindings{}
		}
		if !slices.Contains(c.Spec.AllOf.Default, name) {
			c.Spec.AllOf.Default = append(c.Spec.AllOf.Default, name)
			changed = true
		}
	}
	return changed
}

// MarkMigrated records the migration phase on a workspace config.
func MarkMigrated(c *v1.PolicyConfig, phase string, now time.Time) {
	v1.SetAnnotation(c, v1.PolicyMigratedAtAnnotation, phase+":"+now.UTC().Format(time.RFC3339))
}

// MarkRuntimeMigrated records that a workspace config holds the workspace's timeout ceilings.
func MarkRuntimeMigrated(c *v1.PolicyConfig, now time.Time) {
	v1.SetAnnotation(c, v1.PolicyRuntimeMigratedAtAnnotation, now.UTC().Format(time.RFC3339))
}

// SetOwner makes the target own the config, so the config goes with it.
func SetOwner(c metav1.Object, owner metav1.Object, kind string) {
	if owner.GetUID() == "" {
		return
	}
	ref := metav1.OwnerReference{
		APIVersion: v1.SchemeGroupVersion.String(),
		Kind:       kind,
		Name:       owner.GetName(),
		UID:        owner.GetUID(),
	}
	refs := c.GetOwnerReferences()
	for _, existing := range refs {
		if existing.UID == ref.UID {
			return
		}
	}
	c.SetOwnerReferences(append(refs, ref))
}

// LegacyPhaseA returns what applies to a workspace in the per-scope form of the legacy fields.
// A scope can be written back when every kind of it is checked by the same single low
// utilization policy in allOf.default and nothing in oneOf. A scope that cannot be expressed
// is left out and reported. Policies that always pass are left out.
func LegacyPhaseA(e *policy.Effective) (map[v1.WorkspaceScope]v1.LowUtilizationPolicy,
	map[v1.WorkspaceScope]string, []string) {
	lowUtil := map[v1.WorkspaceScope]v1.LowUtilizationPolicy{}
	idle := map[v1.WorkspaceScope]string{}
	var conflicts []string
	for _, scope := range scopes {
		lu, ok := scopeLowUtil(e, scope)
		switch {
		case !ok:
			conflicts = append(conflicts, fmt.Sprintf("lowUtilization[%s]", scope))
		case lu != nil:
			lowUtil[scope] = *lu
		}
	}
	for _, scope := range policy.IdleTimeScopes() {
		if value, _ := e.IdleTime("", nil, policy.RuleKindsOfScope(policy.RuleIdleTime, scope)[0]); value != "" {
			idle[scope] = value
		}
	}
	return lowUtil, idle, conflicts
}

// scopeLowUtil returns the low utilization policy that checks every kind of a scope, nil when
// no kind is checked, and false when the scope cannot be expressed by one legacy value.
func scopeLowUtil(e *policy.Effective, scope v1.WorkspaceScope) (*v1.LowUtilizationPolicy, bool) {
	var first *v1.LowUtilizationPolicy
	for i, kind := range policy.KindsOfScope(scope) {
		allOf, oneOf := e.Matched("", nil, kind)
		allOf = policy.WithRule(allOf, policy.RuleLowUtilization, kind)
		if len(policy.WithRule(oneOf, policy.RuleLowUtilization, kind)) > 0 {
			return nil, false
		}
		var value *v1.LowUtilizationPolicy
		for _, b := range allOf {
			if b.Policy.Spec.Rules.LowUtilization.Disabled {
				continue
			}
			if value != nil {
				return nil, false
			}
			value = b.Policy.Spec.Rules.LowUtilization
		}
		if i == 0 {
			first = value
			continue
		}
		if !reflect.DeepEqual(first, value) {
			return nil, false
		}
	}
	if first == nil {
		return nil, true
	}
	return first.DeepCopy(), true
}

// ScopePolicyName returns the name of the policy that holds one scope's value of a rule written
// through the workspace API.
func ScopePolicyName(workspace, rule string, scope v1.WorkspaceScope) string {
	return fmt.Sprintf("%s-%s-%s", workspace, strings.ToLower(rule), strings.ToLower(string(scope)))
}

// ScopeChange is how a config changes to set one scope's value of a rule.
type ScopeChange struct {
	// The policy to create or update, nil when the value is removed.
	Upsert *v1.Policy
	// Policies no longer bound by the config. The caller deletes them when no other config
	// binds them.
	Unbound []string
}

// SetScope binds, in allOf.default, a policy holding a rule's value for the kinds of one scope,
// or removes the scope's value when value is nil. Policies in allOf.default that set only this
// rule and only for kinds of the scope are replaced. Any other policy that sets the rule for a
// kind of the scope cannot be expressed per scope and makes SetScope fail.
func SetScope(c *v1.PolicyConfig, policies map[string]*v1.Policy, workspace, ruleName string,
	scope v1.WorkspaceScope, value *v1.PolicyRules) (*ScopeChange, error) {
	rule := policy.RuleOf(ruleName)
	kinds := policy.RuleKindsOfScope(ruleName, scope)
	if len(kinds) == 0 {
		return nil, fmt.Errorf("%s does not apply to scope %s", ruleName, scope)
	}
	change := &ScopeChange{}
	var replace []string
	for _, s := range []struct {
		set      policy.Set
		bindings *v1.PolicyBindings
	}{{policy.SetAllOf, c.Spec.AllOf}, {policy.SetOneOf, c.Spec.OneOf}} {
		for _, name := range s.bindings.PolicyNames() {
			p := policies[name]
			if p == nil || !rule.IsSet(&p.Spec.Rules) || !touches(p, kinds) {
				continue
			}
			if s.set == policy.SetAllOf && slices.Contains(c.Spec.AllOf.Default, name) &&
				len(policy.SetRules(&p.Spec.Rules)) == 1 && within(p, rule, kinds) {
				replace = append(replace, name)
				continue
			}
			return nil, fmt.Errorf("Policy %s in %s also sets %s for scope %s; edit it through the Policy API",
				name, s.set, ruleName, scope)
		}
	}
	name := ScopePolicyName(workspace, ruleName, scope)
	for _, old := range replace {
		if value != nil && old == name {
			continue
		}
		c.Spec.AllOf.Default = slices.DeleteFunc(c.Spec.AllOf.Default, func(n string) bool { return n == old })
		change.Unbound = append(change.Unbound, old)
	}
	if value == nil {
		return change, nil
	}
	rules := *value.DeepCopy()
	if rules.LowUtilization != nil {
		lu := NormalizeLowUtil(*rules.LowUtilization)
		rules.LowUtilization = &lu
	}
	change.Upsert = &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.PolicySpec{WorkloadKinds: kinds, Rules: rules},
	}
	AttachDefault(c, name)
	return change, nil
}

// touches reports whether a policy applies to any of the kinds.
func touches(p *v1.Policy, kinds []string) bool {
	return slices.ContainsFunc(kinds, func(kind string) bool { return policy.AppliesToKind(p, kind) })
}

// within reports whether every kind a policy applies the rule to is one of the kinds.
func within(p *v1.Policy, rule *policy.Rule, kinds []string) bool {
	if len(p.Spec.WorkloadKinds) == 0 {
		for _, kind := range policy.Kinds() {
			if rule.AppliesTo(kind) && !slices.Contains(kinds, kind) {
				return false
			}
		}
		return true
	}
	for _, kind := range p.Spec.WorkloadKinds {
		if rule.AppliesTo(kind) && !slices.Contains(kinds, kind) {
			return false
		}
	}
	return true
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedScopes[V any](m map[v1.WorkspaceScope]V) []v1.WorkspaceScope {
	out := make([]v1.WorkspaceScope, 0, len(m))
	for scope := range m {
		out = append(out, scope)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

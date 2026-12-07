/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"context"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// Source names which config applies to a workspace.
type Source string

const (
	// The workspace's own WorkloadPolicyConfig.
	SourceWorkspace Source = "workspace"
	// The workspace has no config; its legacy fields act as one.
	SourceLegacy Source = "legacy"
	// The workspace has neither; the config of its cluster applies.
	SourceCluster Source = "cluster"
	SourceNone    Source = "none"
)

// LegacyPolicyPrefix starts the names of the policies made up from legacy workspace fields.
const LegacyPolicyPrefix = "legacy-"

// Bound is a policy matched through a config, with where it is bound.
type Bound struct {
	Policy *v1.WorkloadPolicy
	Set    Set
	Level  Level
	// The team id at LevelTeam, the user id at LevelUser.
	Key string
}

// Name returns the policy name.
func (b Bound) Name() string {
	return b.Policy.Name
}

// LevelName returns the level, with the team id for a team: default, team:<id> or user.
func (b Bound) LevelName() string {
	if b.Level == LevelTeam {
		return string(LevelTeam) + ":" + b.Key
	}
	return string(b.Level)
}

// Effective is the config that applies to one workspace and the policies it references.
type Effective struct {
	// The workspace, nil when it does not exist.
	Workspace *v1.Workspace
	// The config that applies. For SourceLegacy it is made up from the legacy fields and has
	// no name. Nil for SourceNone.
	Config *v1.WorkloadPolicyConfig
	Source Source
	// Referenced policies by name.
	Policies map[string]*v1.WorkloadPolicy
	// Names the config references that do not exist.
	Missing []string
}

// ConfigName returns the name of the config that applies, or "".
func (e *Effective) ConfigName() string {
	if e == nil || e.Config == nil {
		return ""
	}
	return e.Config.Name
}

// Load reads the workspace and the config and policies that apply to it. Missing objects are
// not errors.
func Load(ctx context.Context, c client.Reader, workspaceID string) (*Effective, error) {
	e, err := load(ctx, c, workspaceID)
	if err != nil {
		LoadErrorsTotal.Inc()
	}
	return e, err
}

func load(ctx context.Context, c client.Reader, workspaceID string) (*Effective, error) {
	if workspaceID == "" {
		return &Effective{Source: SourceNone}, nil
	}
	ws := &v1.Workspace{}
	if err := c.Get(ctx, client.ObjectKey{Name: workspaceID}, ws); err != nil {
		if apierrors.IsNotFound(err) {
			return &Effective{Source: SourceNone}, nil
		}
		return nil, err
	}
	getConfig := func(name string) (*v1.WorkloadPolicyConfig, error) {
		cfg := &v1.WorkloadPolicyConfig{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, cfg); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return cfg, nil
	}
	wsConfig, err := getConfig(v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetWorkspace, ws.Name))
	if err != nil {
		return nil, err
	}
	var clusterConfig *v1.WorkloadPolicyConfig
	if wsConfig == nil && len(legacyPolicies(ws)) == 0 && ws.Spec.Cluster != "" {
		if clusterConfig, err = getConfig(v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetCluster, ws.Spec.Cluster)); err != nil {
			return nil, err
		}
	}
	var getErr error
	e := resolve(ws, wsConfig, clusterConfig, func(name string) *v1.WorkloadPolicy {
		p := &v1.WorkloadPolicy{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, p); err != nil {
			if !apierrors.IsNotFound(err) && getErr == nil {
				getErr = err
			}
			return nil
		}
		return p
	})
	if getErr != nil {
		return nil, getErr
	}
	return e, nil
}

// resolve picks the config of a workspace: its own, else its legacy fields, else its cluster's.
func resolve(ws *v1.Workspace, wsConfig, clusterConfig *v1.WorkloadPolicyConfig,
	lookup func(string) *v1.WorkloadPolicy) *Effective {
	e := &Effective{Workspace: ws, Source: SourceNone, Policies: map[string]*v1.WorkloadPolicy{}}
	if ws == nil {
		return e
	}
	switch {
	case wsConfig != nil:
		e.Config, e.Source = wsConfig, SourceWorkspace
	case len(legacyPolicies(ws)) > 0:
		cfg := &v1.WorkloadPolicyConfig{Spec: v1.WorkloadPolicyConfigSpec{
			Target: v1.WorkloadPolicyTarget{Kind: v1.WorkloadPolicyTargetWorkspace, Name: ws.Name},
			AllOf:  &v1.PolicyBindings{},
		}}
		for _, p := range legacyPolicies(ws) {
			cfg.Spec.AllOf.Default = append(cfg.Spec.AllOf.Default, p.Name)
			e.Policies[p.Name] = p
		}
		e.Config, e.Source = cfg, SourceLegacy
		return e
	case clusterConfig != nil:
		e.Config, e.Source = clusterConfig, SourceCluster
	default:
		return e
	}
	for _, b := range []*v1.PolicyBindings{e.Config.Spec.AllOf, e.Config.Spec.OneOf} {
		for _, name := range b.PolicyNames() {
			if _, ok := e.Policies[name]; ok || slices.Contains(e.Missing, name) {
				continue
			}
			if p := lookup(name); p != nil {
				e.Policies[name] = p
			} else {
				e.Missing = append(e.Missing, name)
				MissingPolicyTotal.Inc()
			}
		}
	}
	return e
}

// legacyPolicies makes one policy per scope of the workspace's legacy low utilization field,
// and one per scope of its legacy idle time that applies to some kind: Sandbox, and Train for
// PyTorchJobs. Idle times of other scopes never applied.
func legacyPolicies(ws *v1.Workspace) []*v1.WorkloadPolicy {
	var policies []*v1.WorkloadPolicy
	for _, scope := range legacyScopes() {
		if lu := ws.GetLowUtilization(scope); lu != nil {
			policies = append(policies, &v1.WorkloadPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: LegacyPolicyPrefix + "lowutilization-" + strings.ToLower(string(scope))},
				Spec: v1.WorkloadPolicySpec{
					WorkloadKinds: KindsOfScope(scope),
					Rules:         v1.PolicyRules{LowUtilization: lu.DeepCopy()},
				},
			})
		}
	}
	for _, scope := range IdleTimeScopes() {
		if idle := ws.GetIdleTime(scope); idle != "" {
			policies = append(policies, &v1.WorkloadPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: LegacyPolicyPrefix + "idletime-" + strings.ToLower(string(scope))},
				Spec: v1.WorkloadPolicySpec{
					WorkloadKinds: RuleKindsOfScope(RuleIdleTime, scope),
					Rules:         v1.PolicyRules{IdleTime: idle},
				},
			})
		}
	}
	return policies
}

// RuleKindsOfScope returns the kinds of a scope a rule applies to.
func RuleKindsOfScope(ruleName string, scope v1.WorkspaceScope) []string {
	rule := RuleOf(ruleName)
	var kinds []string
	for _, kind := range KindsOfScope(scope) {
		if rule != nil && rule.AppliesTo(kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// IdleTimeScopes returns the scopes whose legacy idle time applies to some kind, sorted.
func IdleTimeScopes() []v1.WorkspaceScope {
	var out []v1.WorkspaceScope
	for _, scope := range legacyScopes() {
		if len(RuleKindsOfScope(RuleIdleTime, scope)) > 0 {
			out = append(out, scope)
		}
	}
	return out
}

// legacyScopes returns the scopes of the legacy fields, sorted.
func legacyScopes() []v1.WorkspaceScope {
	return []v1.WorkspaceScope{v1.AuthoringScope, v1.CICDScope, v1.InferScope, v1.RayScope, v1.SandboxScope, v1.TrainScope}
}

// Index resolves many workspaces from one list of workspaces, configs and policies.
type Index struct {
	workspaces map[string]*v1.Workspace
	configs    map[string]*v1.WorkloadPolicyConfig
	policies   map[string]*v1.WorkloadPolicy
}

// LoadIndex lists every workspace, config and policy.
func LoadIndex(ctx context.Context, c client.Reader) (*Index, error) {
	x, err := loadIndex(ctx, c)
	if err != nil {
		LoadErrorsTotal.Inc()
	}
	return x, err
}

func loadIndex(ctx context.Context, c client.Reader) (*Index, error) {
	workspaces := &v1.WorkspaceList{}
	if err := c.List(ctx, workspaces); err != nil {
		return nil, err
	}
	configs := &v1.WorkloadPolicyConfigList{}
	if err := c.List(ctx, configs); err != nil {
		return nil, err
	}
	policies := &v1.WorkloadPolicyList{}
	if err := c.List(ctx, policies); err != nil {
		return nil, err
	}
	return NewIndex(workspaces.Items, configs.Items, policies.Items), nil
}

// NewIndex indexes the given objects.
func NewIndex(workspaces []v1.Workspace, configs []v1.WorkloadPolicyConfig, policies []v1.WorkloadPolicy) *Index {
	x := &Index{
		workspaces: make(map[string]*v1.Workspace, len(workspaces)),
		configs:    make(map[string]*v1.WorkloadPolicyConfig, len(configs)),
		policies:   make(map[string]*v1.WorkloadPolicy, len(policies)),
	}
	for i := range workspaces {
		x.workspaces[workspaces[i].Name] = &workspaces[i]
	}
	for i := range configs {
		x.configs[configs[i].Name] = &configs[i]
	}
	for i := range policies {
		x.policies[policies[i].Name] = &policies[i]
	}
	return x
}

// For returns what applies to one workspace.
func (x *Index) For(workspaceID string) *Effective {
	ws := x.workspaces[workspaceID]
	var wsConfig, clusterConfig *v1.WorkloadPolicyConfig
	if ws != nil {
		wsConfig = x.configs[v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetWorkspace, ws.Name)]
		if ws.Spec.Cluster != "" {
			clusterConfig = x.configs[v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetCluster, ws.Spec.Cluster)]
		}
	}
	return resolve(ws, wsConfig, clusterConfig, func(name string) *v1.WorkloadPolicy { return x.policies[name] })
}

// Workspace returns the indexed workspace, or nil.
func (x *Index) Workspace(workspaceID string) *v1.Workspace {
	return x.workspaces[workspaceID]
}

// Matched returns the policies of the config that match a user in the given teams and apply to
// a workload kind, split by set. Within a set: default first, then teams by id, then the user.
func (e *Effective) Matched(user string, teams []string, kind string) (allOf, oneOf []Bound) {
	if e == nil || e.Config == nil {
		return nil, nil
	}
	return e.matched(e.Config.Spec.AllOf, SetAllOf, user, teams, kind),
		e.matched(e.Config.Spec.OneOf, SetOneOf, user, teams, kind)
}

func (e *Effective) matched(b *v1.PolicyBindings, set Set, user string, teams []string, kind string) []Bound {
	if b == nil {
		return nil
	}
	var bounds []Bound
	add := func(names []string, level Level, key string) {
		for _, name := range names {
			p := e.Policies[name]
			if p == nil || !AppliesToKind(p, kind) {
				continue
			}
			bounds = append(bounds, Bound{Policy: p, Set: set, Level: level, Key: key})
		}
	}
	add(b.Default, LevelDefault, "")
	sorted := slices.Clone(teams)
	slices.Sort(sorted)
	for _, team := range slices.Compact(sorted) {
		add(b.Teams[team], LevelTeam, team)
	}
	if user != "" {
		add(b.Users[user], LevelUser, user)
	}
	return bounds
}

// AppliesToKind reports whether a policy applies to a workload kind.
func AppliesToKind(p *v1.WorkloadPolicy, kind string) bool {
	return len(p.Spec.WorkloadKinds) == 0 || slices.Contains(p.Spec.WorkloadKinds, kind)
}

// WithRule keeps the bound policies that set a rule that applies to the kind.
func WithRule(bounds []Bound, name, kind string) []Bound {
	rule := RuleOf(name)
	if rule == nil || !rule.AppliesTo(kind) {
		return nil
	}
	var kept []Bound
	for _, b := range bounds {
		if rule.IsSet(&b.Policy.Spec.Rules) {
			kept = append(kept, b)
		}
	}
	return kept
}

// LowUtilSet is what decides the low utilization of one workload: the workload is idle when
// some policy in AllOf finds it idle and no policy in OneOf finds it active.
type LowUtilSet struct {
	Source Source
	Config string
	AllOf  []Bound
	OneOf  []Bound
}

// LowUtilization returns the policies that decide the low utilization of a workload, or nil
// when the workload is not checked: no policy in allOf checks it, or a policy in oneOf is
// disabled. Disabled policies in allOf always pass and are dropped. The exemptions of important
// users, managers and annotated workloads are applied by the caller.
func (e *Effective) LowUtilization(user string, teams []string, kind string) *LowUtilSet {
	allOf, oneOf := e.Matched(user, teams, kind)
	allOf, oneOf = WithRule(allOf, RuleLowUtilization, kind), WithRule(oneOf, RuleLowUtilization, kind)
	for _, b := range oneOf {
		if b.Policy.Spec.Rules.LowUtilization.Disabled {
			return nil
		}
	}
	set := &LowUtilSet{Source: e.Source, Config: e.ConfigName(), OneOf: oneOf}
	for _, b := range allOf {
		if !b.Policy.Spec.Rules.LowUtilization.Disabled {
			set.AllOf = append(set.AllOf, b)
		}
	}
	if len(set.AllOf) == 0 {
		return nil
	}
	return set
}

// IdleTime returns the sandbox idle timeout of a workload and the policy it comes from: the
// longest in oneOf when oneOf matches, else the shortest in allOf. "-1" is the longest and
// takes no part in the shortest. "" means no idle timeout; the policy is then the one that sets
// "-1", or nil when no policy sets an idle time.
func (e *Effective) IdleTime(user string, teams []string, kind string) (string, *Bound) {
	allOf, oneOf := e.Matched(user, teams, kind)
	allOf, oneOf = WithRule(allOf, RuleIdleTime, kind), WithRule(oneOf, RuleIdleTime, kind)
	if len(oneOf) > 0 {
		var best *Bound
		var longest time.Duration
		for i := range oneOf {
			value := oneOf[i].Policy.Spec.Rules.IdleTime
			if value == v1.NoLimitStr {
				return "", &oneOf[i]
			}
			if d, err := time.ParseDuration(value); err == nil && (best == nil || d > longest) {
				best, longest = &oneOf[i], d
			}
		}
		if best != nil {
			return best.Policy.Spec.Rules.IdleTime, best
		}
	}
	var best *Bound
	var shortest time.Duration
	for i := range allOf {
		d, err := time.ParseDuration(allOf[i].Policy.Spec.Rules.IdleTime)
		if err != nil {
			continue
		}
		if best == nil || d < shortest {
			best, shortest = &allOf[i], d
		}
	}
	switch {
	case best != nil:
		return best.Policy.Spec.Rules.IdleTime, best
	case len(allOf) > 0:
		return "", &allOf[0]
	default:
		return "", nil
	}
}

/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package policytest builds the policies of test fixtures.
package policytest

import (
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// Quota is the resource and timeout ceilings of one workspace.
type Quota struct {
	Workspace string
	// The ceiling of each user and the timeouts by scope, held by the default tier.
	MaxResources *v1.ResourceCap
	MaxRuntime   map[string]int
	// The users' own ceilings by user id. A dimension or scope an own ceiling leaves out is taken
	// from the default tier.
	Users map[string]Own
	// The team totals by team id.
	Teams map[string]v1.ResourceCap
}

// Own is a user's own ceiling in a workspace.
type Own struct {
	MaxResources *v1.ResourceCap
	MaxRuntime   map[string]int
}

// WithQuota returns the objects with the policies and the config holding each quota added: the
// default tier at allOf.default, a tier per user with an own ceiling at allOf.users, and the team
// totals at allOf.teams. A user's own resource ceiling is also held by a personal policy at
// oneOf.users when the workspace has team totals, so the team totals leave it out. A quota whose
// workspace is not among the objects gets one.
func WithQuota(objs []client.Object, quotas ...Quota) []client.Object {
	workspaces := map[string]*v1.Workspace{}
	for _, o := range objs {
		if ws, ok := o.(*v1.Workspace); ok {
			workspaces[ws.Name] = ws
		}
	}
	out := slices.Clone(objs)
	for _, q := range quotas {
		ws := workspaces[q.Workspace]
		if ws == nil {
			ws = &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: q.Workspace}}
			workspaces[q.Workspace] = ws
			out = append(out, ws)
		}
		cfg := policy.NewWorkspaceConfig(ws, nil)
		if r := rules(q.MaxResources, q.MaxRuntime); r != nil {
			p := tier(q.Workspace, "default", *r)
			policy.AttachDefault(cfg, p.Name)
			out = append(out, p)
		}
		for _, user := range slices.Sorted(maps.Keys(q.Users)) {
			own := q.Users[user]
			r := rules(mergeCap(own.MaxResources, q.MaxResources), mergeRuntime(own.MaxRuntime, q.MaxRuntime))
			if r == nil {
				continue
			}
			p := tier(q.Workspace, user, *r)
			bindUser(&cfg.Spec.AllOf, user, p.Name)
			out = append(out, p)
			if own.MaxResources != nil && len(q.Teams) > 0 {
				personal := policy.NewPersonalPolicy(q.Workspace, user, v1.PolicyRules{MaxResources: own.MaxResources.DeepCopy()})
				bindUser(&cfg.Spec.OneOf, user, personal.Name)
				out = append(out, personal)
			}
		}
		for _, team := range slices.Sorted(maps.Keys(q.Teams)) {
			total := q.Teams[team]
			p := &v1.Policy{
				ObjectMeta: metav1.ObjectMeta{Name: policy.PolicyName(q.Workspace, "team", team)},
				Spec:       v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: &total}},
			}
			v1.SetLabel(p, v1.PolicyWorkspaceLabel, q.Workspace)
			if cfg.Spec.AllOf == nil {
				cfg.Spec.AllOf = &v1.PolicyBindings{}
			}
			if cfg.Spec.AllOf.Teams == nil {
				cfg.Spec.AllOf.Teams = map[string][]string{}
			}
			cfg.Spec.AllOf.Teams[team] = append(cfg.Spec.AllOf.Teams[team], p.Name)
			out = append(out, p)
		}
		out = append(out, cfg)
	}
	return out
}

// Ceiling returns a workspace and the policy and config binding the rules at its allOf.default.
func Ceiling(workspace string, rules v1.PolicyRules) []client.Object {
	return []client.Object{
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: workspace}},
		&v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: workspace + "-ceiling"}, Spec: v1.PolicySpec{Rules: rules}},
		&v1.PolicyConfig{
			ObjectMeta: metav1.ObjectMeta{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, workspace)},
			Spec: v1.PolicyConfigSpec{
				Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: workspace},
				AllOf:  &v1.PolicyBindings{Default: []string{workspace + "-ceiling"}},
			},
		},
	}
}

// tier returns a tier holding the rules.
func tier(workspace, name string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: policy.PolicyName(workspace, "tier", name)},
		Spec:       v1.PolicySpec{Rules: rules},
	}
	v1.SetLabel(p, v1.PolicyTierLabel, v1.TrueStr)
	return p
}

// bindUser binds a policy at users[user] of the bindings, making them when nil.
func bindUser(set **v1.PolicyBindings, user, name string) {
	if *set == nil {
		*set = &v1.PolicyBindings{}
	}
	if (*set).Users == nil {
		(*set).Users = map[string][]string{}
	}
	(*set).Users[user] = append((*set).Users[user], name)
}

// rules returns the rules holding a resource ceiling and timeouts, nil when neither is set.
func rules(c *v1.ResourceCap, runtime map[string]int) *v1.PolicyRules {
	if c == nil && len(runtime) == 0 {
		return nil
	}
	r := &v1.PolicyRules{MaxResources: c.DeepCopy()}
	if len(runtime) > 0 {
		r.MaxRuntime = maps.Clone(runtime)
	}
	return r
}

// mergeCap returns the own ceiling with each dimension it leaves out taken from the default one.
func mergeCap(own, def *v1.ResourceCap) *v1.ResourceCap {
	if own == nil {
		return def.DeepCopy()
	}
	out := own.DeepCopy()
	if def != nil {
		for _, f := range []struct {
			out *string
			def string
		}{{&out.CPU, def.CPU}, {&out.Memory, def.Memory}, {&out.GPU, def.GPU}} {
			if *f.out == "" {
				*f.out = f.def
			}
		}
	}
	return out
}

// mergeRuntime returns the default timeouts with each scope the own timeouts set taken from them.
func mergeRuntime(own, def map[string]int) map[string]int {
	out := map[string]int{}
	for _, m := range []map[string]int{def, own} {
		maps.Copy(out, m)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

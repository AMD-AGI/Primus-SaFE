/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

// Options tunes a migration run.
type Options struct {
	// Also binds the policies of the cluster config's allOf.default in the configs the run
	// creates, and in the workspace configs an earlier migration created.
	AttachClusterDefault bool
	// Also moves the workspaces' Qos maxRuntime into their configs, see PhaseARuntime.
	MaxRuntime bool
	// Also moves the maxRuntime of workspaces where users have their own, dropping those. Without
	// it such workspaces keep their Qos maxRuntime.
	DropPersonalRuntime bool
	// Also moves the workspaces' Qos resource ceilings and team totals and the users' own
	// resource ceilings into their configs and marks the configs for phase b, see PhaseB.
	Quota bool
	Now   func() time.Time
}

// Result is what a run does to one workspace.
type Result struct {
	Workspace string
	// create, attach or skip.
	Action   string
	Config   string
	Policies []string
	Notes    []string
	Error    string
}

// Plan is what a run creates and updates.
type Plan struct {
	Policies []*v1.Policy
	Create   []*v1.PolicyConfig
	Update   []*v1.PolicyConfig
	Results  []*Result
}

// NewPlan reads every workspace, config and policy and plans phase a: a config for each
// workspace that has none and has legacy low utilization or idle time, binding one policy per
// scope. Workspaces without legacy fields keep falling back to their cluster's config. With
// MaxRuntime, the Qos maxRuntime of each workspace is bound in its config too and the config is
// marked as holding the timeout ceilings. With Quota, the resource ceilings and team totals of
// each workspace are bound too and the config is marked for phase b. A config created only for
// those starts from the bindings of the cluster config the workspace fell back to. A Qos whose
// workspace is gone is not moved and is reported.
func NewPlan(ctx context.Context, c client.Reader, opts Options) (*Plan, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	workspaces := &v1.WorkspaceList{}
	if err := c.List(ctx, workspaces); err != nil {
		return nil, err
	}
	configs := &v1.PolicyConfigList{}
	if err := c.List(ctx, configs); err != nil {
		return nil, err
	}
	policies := &v1.PolicyList{}
	if err := c.List(ctx, policies); err != nil {
		return nil, err
	}
	existingConfigs := map[string]*v1.PolicyConfig{}
	for i := range configs.Items {
		existingConfigs[configs.Items[i].Name] = &configs.Items[i]
	}
	existingPolicies := map[string]*v1.Policy{}
	for i := range policies.Items {
		existingPolicies[policies.Items[i].Name] = &policies.Items[i]
	}
	qosByName := map[string]*v1.Qos{}
	users := &v1.UserList{}
	if opts.MaxRuntime || opts.Quota {
		qosList := &v1.QosList{}
		if err := c.List(ctx, qosList); err != nil {
			return nil, err
		}
		for i := range qosList.Items {
			qosByName[qosList.Items[i].Name] = &qosList.Items[i]
		}
		if err := c.List(ctx, users); err != nil {
			return nil, err
		}
		sort.Slice(users.Items, func(i, j int) bool { return users.Items[i].Name < users.Items[j].Name })
	}
	sort.Slice(workspaces.Items, func(i, j int) bool { return workspaces.Items[i].Name < workspaces.Items[j].Name })

	plan := &Plan{}
	if opts.Quota {
		live := map[string]bool{}
		for i := range workspaces.Items {
			live[workspaces.Items[i].Name] = true
		}
		for _, name := range slices.Sorted(maps.Keys(qosByName)) {
			if !live[name] && qos.HasLegacyQuota(nil, qosByName[name], name) {
				plan.Results = append(plan.Results, &Result{Workspace: name, Action: "skip",
					Notes: []string{"the workspace is gone, its Qos is not moved; delete it once confirmed"}})
			}
		}
	}
	planned := map[string]bool{}
	clusterDefault := func(ws *v1.Workspace) []string {
		cfg := existingConfigs[v1.PolicyConfigName(v1.PolicyTargetCluster, ws.Spec.Cluster)]
		if !opts.AttachClusterDefault || ws.Spec.Cluster == "" || cfg == nil || cfg.Spec.AllOf == nil {
			return nil
		}
		return cfg.Spec.AllOf.Default
	}
	// add records the policies of a workspace and plans the missing ones. It reports false when
	// one exists with other content.
	add := func(r *Result, made []*v1.Policy) bool {
		for _, p := range made {
			r.Policies = append(r.Policies, p.Name)
			if existing := existingPolicies[p.Name]; existing != nil {
				if !reflect.DeepEqual(existing.Spec, p.Spec) {
					r.Error = fmt.Sprintf("Policy %s exists with other content", p.Name)
				}
				continue
			}
			if !planned[p.Name] {
				planned[p.Name] = true
				plan.Policies = append(plan.Policies, p)
			}
		}
		return r.Error == ""
	}
	// setting returns the named policies that set a rule.
	setting := func(isSet func(*v1.PolicyRules) bool, names ...[]string) []string {
		var found []string
		for _, list := range names {
			for _, name := range list {
				if p := existingPolicies[name]; p != nil && isSet(&p.Spec.Rules) && !slices.Contains(found, name) {
					found = append(found, name)
				}
			}
		}
		return found
	}
	setsRuntime := func(names ...[]string) []string {
		return setting(func(r *v1.PolicyRules) bool { return r.MaxRuntime != nil }, names...)
	}
	setsQuota := func(names ...[]string) []string {
		return setting(func(r *v1.PolicyRules) bool { return r.MaxResources != nil || r.TeamMaxResources != nil }, names...)
	}
	// keepQuota leaves the resource ceilings of a workspace in its Qos when moving them would
	// combine them with policies that already set them and so change them.
	keepQuota := func(r *Result, config string, names []string) {
		r.Notes = append(r.Notes, fmt.Sprintf("resource ceilings kept in the Qos: %s binds %s, which set "+
			"maxResources or teamMaxResources and would change them; move them by hand", config, strings.Join(names, ", ")))
	}
	// keepRuntime leaves the timeout ceilings of a workspace in its Qos when moving them would
	// combine them with policies that already set maxRuntime and so change them.
	keepRuntime := func(r *Result, config string, names []string) {
		r.Notes = append(r.Notes, fmt.Sprintf("maxRuntime kept in the Qos: %s binds %s, which set maxRuntime "+
			"and would change the timeout ceilings; move them by hand", config, strings.Join(names, ", ")))
	}
	for i := range workspaces.Items {
		ws := &workspaces.Items[i]
		if !ws.GetDeletionTimestamp().IsZero() {
			continue
		}
		r := &Result{Workspace: ws.Name, Config: v1.PolicyConfigName(v1.PolicyTargetWorkspace, ws.Name)}
		plan.Results = append(plan.Results, r)
		var runtime []*v1.Policy
		moveRuntime, legacyRuntime := opts.MaxRuntime, false
		if moveRuntime {
			var personal []string
			runtime, personal, r.Notes = PhaseARuntime(qosByName[ws.Name], users.Items, ws.Name)
			legacyRuntime = len(runtime) > 0 || len(personal) > 0
			switch {
			case len(personal) > 0 && !opts.DropPersonalRuntime:
				r.Notes = append(r.Notes, fmt.Sprintf("maxRuntime kept in the Qos: %s; personal timeout ceilings "+
					"are no longer supported, rerun with --drop-personal-runtime to drop them", strings.Join(personal, ", ")))
				runtime, moveRuntime = nil, false
			case len(personal) > 0:
				r.Notes = append(r.Notes, "dropped personal timeout ceilings: "+strings.Join(personal, ", "))
			}
		}
		var quota []Binding
		moveQuota := opts.Quota && HasPhaseB(qosByName[ws.Name], users.Items, ws.Name)
		if moveQuota {
			var notes []string
			var err error
			quota, notes, err = PhaseB(qosByName[ws.Name], users.Items, ws.Name)
			r.Notes = append(r.Notes, notes...)
			if err != nil {
				r.Action, r.Error = "skip", err.Error()
				continue
			}
		}
		if cfg := existingConfigs[r.Config]; cfg != nil {
			updated := cfg.DeepCopy()
			changed := false
			if names := clusterDefault(ws); madeByMigration(cfg, names) && AttachDefault(updated, names...) {
				r.Policies, changed = names, true
			}
			if moveRuntime && v1.GetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation) == "" && legacyRuntime {
				if bound := setsRuntime(boundNames(cfg)...); len(bound) > 0 {
					keepRuntime(r, cfg.Name, bound)
					moveRuntime = false
				}
			}
			if moveRuntime && v1.GetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation) == "" {
				if !add(r, runtime) {
					r.Action = "skip"
					continue
				}
				for _, p := range runtime {
					AttachDefault(updated, p.Name)
				}
				MarkRuntimeMigrated(updated, opts.Now())
				changed = true
			}
			if moveQuota && cfg.MigratedPhase() != v1.PolicyMigratedPhaseB {
				if bound := setsQuota(boundNames(cfg)...); len(bound) > 0 {
					keepQuota(r, cfg.Name, bound)
				} else {
					if !add(r, policiesOf(quota)) {
						r.Action = "skip"
						continue
					}
					for _, b := range quota {
						Bind(updated, b)
					}
					MarkMigrated(updated, v1.PolicyMigratedPhaseB, opts.Now())
					changed = true
				}
			}
			if !changed {
				r.Action = "skip"
				r.Notes = append(r.Notes, "has a config")
				continue
			}
			r.Action = "attach"
			plan.Update = append(plan.Update, updated)
			continue
		}
		made, notes := PhaseA(ws)
		r.Notes = append(r.Notes, notes...)
		inherited := clusterBindings(existingConfigs, ws)
		kept := false
		if len(made) == 0 && inherited != nil {
			if moveRuntime && legacyRuntime {
				if bound := setsRuntime(boundNames(inherited)...); len(bound) > 0 {
					keepRuntime(r, inherited.Name, bound)
					runtime, moveRuntime, kept = nil, false, true
				}
			}
			if moveQuota {
				if bound := setsQuota(boundNames(inherited)...); len(bound) > 0 {
					keepQuota(r, inherited.Name, bound)
					quota, moveQuota, kept = nil, false, true
				}
			}
		}
		onlyMoved := len(made) == 0 && (moveRuntime && legacyRuntime || moveQuota)
		made = append(made, runtime...)
		if len(made) == 0 && !onlyMoved {
			r.Action = "skip"
			if kept {
				continue
			}
			if opts.MaxRuntime {
				r.Notes = append(r.Notes, "no legacy low utilization, idle time or Qos maxRuntime, the cluster config applies")
			} else {
				r.Notes = append(r.Notes, "no legacy low utilization or idle time, the cluster config applies")
			}
			continue
		}
		r.Action = "create"
		if !add(r, made) || !add(r, policiesOf(quota)) {
			r.Action = "skip"
			continue
		}
		cfg := NewWorkspaceConfig(ws, namesOf(made))
		if onlyMoved {
			// The workspace fell back to its cluster's config, so its own config keeps those bindings.
			if inherited != nil {
				r.Notes = append(r.Notes, "keeps a copy of the bindings of "+inherited.Name+
					"; later changes to it no longer reach this workspace")
				copyBindings(cfg, inherited)
			}
		} else if names := clusterDefault(ws); AttachDefault(cfg, names...) {
			r.Policies = append(slices.Clone(cfg.Spec.AllOf.Default), namesOf(policiesOf(quota))...)
		}
		for _, b := range quota {
			Bind(cfg, b)
		}
		MarkMigrated(cfg, v1.PolicyMigratedPhaseA, opts.Now())
		if moveRuntime {
			MarkRuntimeMigrated(cfg, opts.Now())
		}
		if moveQuota {
			MarkMigrated(cfg, v1.PolicyMigratedPhaseB, opts.Now())
		}
		plan.Create = append(plan.Create, cfg)
	}
	return plan, nil
}

// policiesOf returns the policies of bindings, each once.
func policiesOf(bindings []Binding) []*v1.Policy {
	var out []*v1.Policy
	for _, b := range bindings {
		if !slices.ContainsFunc(out, func(p *v1.Policy) bool { return p.Name == b.Policy.Name }) {
			out = append(out, b.Policy)
		}
	}
	return out
}

func namesOf(policies []*v1.Policy) []string {
	names := make([]string, 0, len(policies))
	for _, p := range policies {
		names = append(names, p.Name)
	}
	return names
}

// clusterBindings returns the config of a workspace's cluster, nil when there is none.
func clusterBindings(configs map[string]*v1.PolicyConfig, ws *v1.Workspace) *v1.PolicyConfig {
	if ws.Spec.Cluster == "" {
		return nil
	}
	return configs[v1.PolicyConfigName(v1.PolicyTargetCluster, ws.Spec.Cluster)]
}

// copyBindings binds in a config everything another config binds, after what it binds already.
func copyBindings(dst, src *v1.PolicyConfig) {
	for _, set := range []struct {
		name     policy.Set
		bindings *v1.PolicyBindings
	}{{policy.SetAllOf, src.Spec.AllOf}, {policy.SetOneOf, src.Spec.OneOf}} {
		if set.bindings == nil {
			continue
		}
		for _, name := range set.bindings.Default {
			Bind(dst, Binding{Set: set.name, Level: policy.LevelDefault, Policy: &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name}}})
		}
		for _, team := range slices.Sorted(maps.Keys(set.bindings.Teams)) {
			for _, name := range set.bindings.Teams[team] {
				Bind(dst, Binding{Set: set.name, Level: policy.LevelTeam, Key: team,
					Policy: &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name}}})
			}
		}
	}
}

// defaultBindings returns the policy names bound at every level of a config.
func boundNames(cfg *v1.PolicyConfig) [][]string {
	var names [][]string
	for _, b := range []*v1.PolicyBindings{cfg.Spec.AllOf, cfg.Spec.OneOf} {
		if b == nil {
			continue
		}
		names = append(names, b.Default)
		for _, key := range slices.Sorted(maps.Keys(b.Teams)) {
			names = append(names, b.Teams[key])
		}
		for _, key := range slices.Sorted(maps.Keys(b.Users)) {
			names = append(names, b.Users[key])
		}
	}
	return names
}

// madeByMigration reports whether a config binds only migrated policies and the given cluster
// default ones, in allOf.default, so binding more of the cluster default changes nothing set by hand.
func madeByMigration(cfg *v1.PolicyConfig, clusterDefault []string) bool {
	if cfg.Spec.OneOf != nil || cfg.Spec.AllOf == nil || len(cfg.Spec.AllOf.Teams) > 0 || len(cfg.Spec.AllOf.Users) > 0 {
		return false
	}
	for _, name := range cfg.Spec.AllOf.Default {
		if !strings.HasPrefix(name, MigratedPolicyPrefix) && !slices.Contains(clusterDefault, name) {
			return false
		}
	}
	return true
}

// Apply creates the planned policies, then the configs, and updates the configs to attach.
// A failed object is recorded on its workspaces and the rest go on. It returns the number of
// workspaces that failed, including those the plan already could not migrate.
func (p *Plan) Apply(ctx context.Context, c client.Client) int {
	failed := map[string]string{}
	for _, policy := range p.Policies {
		if err := c.Create(ctx, policy); err != nil && !apierrors.IsAlreadyExists(err) {
			failed[policy.Name] = err.Error()
		}
	}
	byConfig := map[string]*Result{}
	failures := 0
	for _, r := range p.Results {
		byConfig[r.Config] = r
		if r.Error != "" {
			failures++
		}
	}
	write := func(cfg *v1.PolicyConfig, create bool) {
		r := byConfig[cfg.Name]
		for _, name := range r.Policies {
			if msg, ok := failed[name]; ok {
				r.Error = fmt.Sprintf("Policy %s: %s", name, msg)
				failures++
				return
			}
		}
		var err error
		if create {
			err = c.Create(ctx, cfg)
		} else {
			err = c.Update(ctx, cfg)
		}
		if err != nil {
			r.Error = err.Error()
			failures++
		}
	}
	for _, cfg := range p.Create {
		write(cfg, true)
	}
	for _, cfg := range p.Update {
		write(cfg, false)
	}
	return failures
}

// Write prints the plan, one line per workspace, then the policies it creates.
func (p *Plan) Write(w io.Writer) {
	counts := map[string]int{}
	for _, r := range p.Results {
		counts[r.Action]++
		line := fmt.Sprintf("%-6s %s", r.Action, r.Workspace)
		if len(r.Policies) > 0 {
			line += " policies=" + strings.Join(r.Policies, ",")
		}
		for _, n := range r.Notes {
			line += "; " + n
		}
		if r.Error != "" {
			line += "; ERROR: " + r.Error
		}
		fmt.Fprintln(w, line)
	}
	for _, policy := range p.Policies {
		spec, _ := json.Marshal(policy.Spec)
		fmt.Fprintf(w, "policy %s %s\n", policy.Name, spec)
	}
	fmt.Fprintf(w, "workspaces: %d create, %d attach, %d skip; %d new policies\n",
		counts["create"], counts["attach"], counts["skip"], len(p.Policies))
}

// Difference is one workload kind of one workspace that the legacy fields and the policies
// decide differently.
type Difference struct {
	Workspace string
	Kind      string
	Rule      string
	Legacy    string
	Policies  string
}

// Compare decides every workload kind of every workspace with the legacy fields alone, as
// before the policies, and with the configs and policies, and returns where they differ. With
// maxRuntime it compares the timeout ceilings too: the Qos values alone against what
// policy.ResolveRuntime decides, for every user with an own ceiling in the workspace as well.
// With quota it compares the resource ceilings and team totals the same way, see compareQuota.
func Compare(ctx context.Context, c client.Reader, maxRuntime, quota bool) ([]Difference, error) {
	workspaces := &v1.WorkspaceList{}
	if err := c.List(ctx, workspaces); err != nil {
		return nil, err
	}
	index, err := policy.LoadIndex(ctx, c)
	if err != nil {
		return nil, err
	}
	sort.Slice(workspaces.Items, func(i, j int) bool { return workspaces.Items[i].Name < workspaces.Items[j].Name })
	legacy := policy.NewIndex(workspaces.Items, nil, nil)
	qosByName := map[string]*v1.Qos{}
	users := &v1.UserList{}
	if maxRuntime || quota {
		qosList := &v1.QosList{}
		if err := c.List(ctx, qosList); err != nil {
			return nil, err
		}
		for i := range qosList.Items {
			qosByName[qosList.Items[i].Name] = &qosList.Items[i]
		}
		if err := c.List(ctx, users); err != nil {
			return nil, err
		}
		sort.Slice(users.Items, func(i, j int) bool { return users.Items[i].Name < users.Items[j].Name })
	}
	var diffs []Difference
	for i := range workspaces.Items {
		name := workspaces.Items[i].Name
		before, after := legacy.For(name), index.For(name)
		for _, kind := range policy.Kinds() {
			if b, a := describeLowUtil(before.LowUtilization("", nil, kind)),
				describeLowUtil(after.LowUtilization("", nil, kind)); b != a {
				diffs = append(diffs, Difference{name, kind, policy.RuleLowUtilization, b, a})
			}
			b, _ := before.IdleTime("", nil, kind)
			a, _ := after.IdleTime("", nil, kind)
			if b != a {
				diffs = append(diffs, Difference{name, kind, policy.RuleIdleTime, orNone(b), orNone(a)})
			}
			if maxRuntime {
				diffs = append(diffs, compareRuntime(after, qosByName[name], users.Items, name, kind)...)
			}
		}
		if quota {
			diffs = append(diffs, compareQuota(after, qosByName[name], users.Items, name)...)
		}
	}
	return diffs, nil
}

// compareRuntime compares the timeout ceiling of a kind in a workspace for a user without an own
// ceiling, and for each user with one.
func compareRuntime(after *policy.Effective, q *v1.Qos, users []v1.User, workspace, kind string) []Difference {
	scope := string(policy.ScopeOfKind(kind))
	check := func(user *v1.User) *Difference {
		id := ""
		if user != nil {
			id = user.Name
		}
		b := qos.Resolve(user, q, workspace, scope).RuntimeSeconds
		a, _ := policy.ResolveRuntime(after, b, policy.LegacyRuntime(q, user, workspace), id, kind)
		if a == b {
			return nil
		}
		subject := workspace
		if id != "" {
			subject += " user " + id
		}
		return &Difference{subject, kind, policy.RuleMaxRuntime, seconds(b), seconds(a)}
	}
	var diffs []Difference
	if d := check(nil); d != nil {
		diffs = append(diffs, *d)
	}
	for i := range users {
		if users[i].Spec.Qos == nil || users[i].Spec.Qos.Workspaces[workspace].MaxRuntime[scope] <= 0 {
			continue
		}
		if d := check(&users[i]); d != nil {
			diffs = append(diffs, *d)
		}
	}
	return diffs
}

func seconds(s int) string {
	if s <= 0 {
		return "none"
	}
	return fmt.Sprintf("%ds", s)
}

// describeLowUtil prints the low utilization rules that decide a workload, without where
// they come from.
func describeLowUtil(set *policy.LowUtilSet) string {
	if set == nil {
		return "none"
	}
	part := func(bounds []policy.Bound) []string {
		out := make([]string, 0, len(bounds))
		for _, b := range bounds {
			data, _ := json.Marshal(NormalizeLowUtil(*b.Policy.Spec.Rules.LowUtilization))
			out = append(out, string(data))
		}
		sort.Strings(out)
		return out
	}
	s := "allOf" + fmt.Sprint(part(set.AllOf))
	if len(set.OneOf) > 0 {
		s += " oneOf" + fmt.Sprint(part(set.OneOf))
	}
	return s
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// WriteDifferences prints the differences, one per line.
func WriteDifferences(w io.Writer, diffs []Difference) {
	for _, d := range diffs {
		fmt.Fprintf(w, "differ %s %s %s: legacy %s, policies %s\n", d.Workspace, d.Kind, d.Rule, d.Legacy, d.Policies)
	}
	fmt.Fprintf(w, "differences: %d\n", len(diffs))
}

// WriteBack returns the legacy fields of a workspace that has its own config as what applies
// to it, per scope; scopes that cannot be expressed per scope are left out. It reports whether
// the fields changed.
func WriteBack(ws *v1.Workspace, e *policy.Effective) (bool, []string) {
	lowUtil, idle, conflicts := LegacyPhaseA(e)
	if len(lowUtil) == 0 {
		lowUtil = nil
	}
	if len(idle) == 0 {
		idle = nil
	}
	if reflect.DeepEqual(ws.Spec.LowUtilization, lowUtil) && reflect.DeepEqual(ws.Spec.IdleTime, idle) {
		return false, conflicts
	}
	ws.Spec.LowUtilization, ws.Spec.IdleTime = lowUtil, idle
	return true, conflicts
}

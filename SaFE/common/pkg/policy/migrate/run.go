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
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// Options tunes a migration run.
type Options struct {
	// Also binds the policies of the cluster config's allOf.default in the configs the run
	// creates, and in the workspace configs an earlier migration created.
	AttachClusterDefault bool
	Now                  func() time.Time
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
	Policies []*v1.WorkloadPolicy
	Create   []*v1.WorkloadPolicyConfig
	Update   []*v1.WorkloadPolicyConfig
	Results  []*Result
}

// NewPlan reads every workspace, config and policy and plans phase a: a config for each
// workspace that has none and has legacy low utilization or idle time, binding one policy per
// scope. Workspaces without legacy fields keep falling back to their cluster's config.
func NewPlan(ctx context.Context, c client.Reader, opts Options) (*Plan, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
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
	existingConfigs := map[string]*v1.WorkloadPolicyConfig{}
	for i := range configs.Items {
		existingConfigs[configs.Items[i].Name] = &configs.Items[i]
	}
	existingPolicies := map[string]*v1.WorkloadPolicy{}
	for i := range policies.Items {
		existingPolicies[policies.Items[i].Name] = &policies.Items[i]
	}
	sort.Slice(workspaces.Items, func(i, j int) bool { return workspaces.Items[i].Name < workspaces.Items[j].Name })

	plan := &Plan{}
	planned := map[string]bool{}
	clusterDefault := func(ws *v1.Workspace) []string {
		cfg := existingConfigs[v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetCluster, ws.Spec.Cluster)]
		if !opts.AttachClusterDefault || ws.Spec.Cluster == "" || cfg == nil || cfg.Spec.AllOf == nil {
			return nil
		}
		return cfg.Spec.AllOf.Default
	}
	for i := range workspaces.Items {
		ws := &workspaces.Items[i]
		if !ws.GetDeletionTimestamp().IsZero() {
			continue
		}
		r := &Result{Workspace: ws.Name, Config: v1.WorkloadPolicyConfigName(v1.WorkloadPolicyTargetWorkspace, ws.Name)}
		plan.Results = append(plan.Results, r)
		if cfg := existingConfigs[r.Config]; cfg != nil {
			r.Action = "skip"
			r.Notes = append(r.Notes, "has a config")
			names := clusterDefault(ws)
			if !madeByMigration(cfg, names) {
				continue
			}
			updated := cfg.DeepCopy()
			if AttachDefault(updated, names...) {
				r.Action, r.Notes, r.Policies = "attach", nil, names
				plan.Update = append(plan.Update, updated)
			}
			continue
		}
		made, notes := PhaseA(ws)
		r.Notes = notes
		if len(made) == 0 {
			r.Action = "skip"
			r.Notes = append(r.Notes, "no legacy low utilization or idle time, the cluster config applies")
			continue
		}
		r.Action = "create"
		for _, p := range made {
			r.Policies = append(r.Policies, p.Name)
			if existing := existingPolicies[p.Name]; existing != nil {
				if !reflect.DeepEqual(existing.Spec, p.Spec) {
					r.Error = fmt.Sprintf("WorkloadPolicy %s exists with other content", p.Name)
				}
				continue
			}
			if !planned[p.Name] {
				planned[p.Name] = true
				plan.Policies = append(plan.Policies, p)
			}
		}
		if r.Error != "" {
			r.Action = "skip"
			continue
		}
		cfg := NewWorkspaceConfig(ws, r.Policies)
		if names := clusterDefault(ws); AttachDefault(cfg, names...) {
			r.Policies = cfg.Spec.AllOf.Default
		}
		MarkMigrated(cfg, v1.WorkloadPolicyMigratedPhaseA, opts.Now())
		plan.Create = append(plan.Create, cfg)
	}
	return plan, nil
}

// madeByMigration reports whether a config binds only migrated policies and the given cluster
// default ones, in allOf.default, so binding more of the cluster default changes nothing set by hand.
func madeByMigration(cfg *v1.WorkloadPolicyConfig, clusterDefault []string) bool {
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
	write := func(cfg *v1.WorkloadPolicyConfig, create bool) {
		r := byConfig[cfg.Name]
		for _, name := range r.Policies {
			if msg, ok := failed[name]; ok {
				r.Error = fmt.Sprintf("WorkloadPolicy %s: %s", name, msg)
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
// before the policies, and with the configs and policies, and returns where they differ.
func Compare(ctx context.Context, c client.Reader) ([]Difference, error) {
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
		}
	}
	return diffs, nil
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

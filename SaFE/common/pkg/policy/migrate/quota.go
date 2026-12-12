/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

var invalidNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

// PolicyName joins parts into a policy name. Characters a name may not hold become "-", and a name
// longer than a label value is cut and ends with a hash of the whole.
func PolicyName(parts ...string) string {
	joined := strings.Join(parts, "-")
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(joined), "-"), "-")
	if len(name) <= validation.LabelValueMaxLength && name == strings.ToLower(joined) {
		return name
	}
	sum := sha256.Sum256([]byte(joined))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	if max := validation.LabelValueMaxLength - len(suffix); len(name) > max {
		name = strings.TrimRight(name[:max], "-")
	}
	return name + suffix
}

// DefaultTierName returns the tier name of the default tier of a workspace.
func DefaultTierName(workspace string) string {
	return PolicyName(workspace, "default")
}

// PersonalPolicyName returns the name of the personal policy of a user in a workspace; a runtime
// scope names the policy holding the user's timeout ceiling of that scope.
func PersonalPolicyName(workspace, user string, scope v1.WorkspaceScope) string {
	if scope == "" {
		return PolicyName(workspace, user)
	}
	return PolicyName(workspace, user, "rt", string(scope))
}

// QuotaPlan is what the Qos migration creates and updates.
type QuotaPlan struct {
	Plan
}

// quotaCap returns a copy of a Qos ceiling without the fields that do not limit, nil when none does.
func quotaCap(c *v1.ResourceCap) *v1.ResourceCap {
	if c == nil {
		return nil
	}
	out := &v1.ResourceCap{}
	for _, f := range []struct{ in, out *string }{{&c.CPU, &out.CPU}, {&c.Memory, &out.Memory}, {&c.GPU, &out.GPU}} {
		if v := strings.TrimSpace(*f.in); v != "" && v != "0" {
			*f.out = v
		}
	}
	if *out == (v1.ResourceCap{}) {
		return nil
	}
	return out
}

// quotaRuntime returns the scopes of a timeout map that set a ceiling, sorted.
func quotaRuntime(m map[string]int) []v1.WorkspaceScope {
	var out []v1.WorkspaceScope
	for _, scope := range scopes {
		if m[string(scope)] > 0 && len(policy.KindsOfScope(scope)) > 0 {
			out = append(out, scope)
		}
	}
	return out
}

// tierPolicy returns a policy of a tier of a workspace.
func tierPolicy(name string, ws *v1.Workspace, tier v1.PolicyTier, kinds []string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1.PolicySpec{WorkloadKinds: slices.Clone(kinds), Rules: rules, Tier: &tier},
	}
	v1.SetLabel(p, v1.PolicyWorkspaceLabel, ws.Name)
	v1.SetLabel(p, v1.PolicyTierNameLabel, tier.Name)
	if tier.Personal {
		v1.SetLabel(p, v1.PolicyTypeLabel, v1.PolicyTypePersonal)
	} else {
		v1.SetLabel(p, v1.PolicyTypeLabel, v1.PolicyTypeWorkspaceDefault)
		if ws.Spec.Cluster != "" {
			v1.SetLabel(p, v1.PolicyTierClusterLabel, ws.Spec.Cluster)
		}
	}
	return p
}

// quotaPolicies returns the policies holding the Qos of a workspace: the default tier from the
// workspace ceilings, the personal policies of each user with own ceilings, and the team totals.
// runtimeInPolicies tells that the timeout ceilings of the workspace already moved to policies, so
// neither the workspace nor the users' Qos timeouts apply any more.
func quotaPolicies(ws *v1.Workspace, q *v1.Qos, users []v1.User, runtimeInPolicies bool) (
	defaults []*v1.Policy, personal map[string][]*v1.Policy, teams map[string]*v1.Policy) {
	tier := v1.PolicyTier{Name: DefaultTierName(ws.Name)}
	personal, teams = map[string][]*v1.Policy{}, map[string]*v1.Policy{}
	if q != nil {
		if c := quotaCap(q.Spec.MaxResources); c != nil {
			defaults = append(defaults, tierPolicy(PolicyName(ws.Name, "default"), ws, tier, nil,
				v1.PolicyRules{MaxResources: c}))
		}
		if !runtimeInPolicies {
			for _, scope := range quotaRuntime(q.Spec.MaxRuntime) {
				seconds := q.Spec.MaxRuntime[string(scope)]
				defaults = append(defaults, tierPolicy(PolicyName(ws.Name, "default", "rt", string(scope)), ws, tier,
					policy.KindsOfScope(scope), v1.PolicyRules{MaxRuntime: &seconds}))
			}
		}
		for _, team := range slices.Sorted(maps.Keys(q.Spec.Teams)) {
			if c := quotaCap(q.Spec.Teams[team].MaxResources); c != nil {
				p := &v1.Policy{
					ObjectMeta: metav1.ObjectMeta{Name: PolicyName(ws.Name, "team", team)},
					Spec:       v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: c}},
				}
				v1.SetLabel(p, v1.PolicyWorkspaceLabel, ws.Name)
				teams[team] = p
			}
		}
	}
	own := v1.PolicyTier{Name: tier.Name, Personal: true}
	for i := range users {
		u := &users[i]
		if u.Spec.Qos == nil {
			continue
		}
		scope, ok := u.Spec.Qos.Workspaces[ws.Name]
		if !ok {
			continue
		}
		var made []*v1.Policy
		if c := quotaCap(scope.MaxResources); c != nil {
			made = append(made, tierPolicy(PersonalPolicyName(ws.Name, u.Name, ""), ws, own, nil,
				v1.PolicyRules{MaxResources: c}))
		}
		for _, s := range quotaRuntime(scope.MaxRuntime) {
			if runtimeInPolicies {
				break
			}
			seconds := scope.MaxRuntime[string(s)]
			made = append(made, tierPolicy(PersonalPolicyName(ws.Name, u.Name, s), ws, own,
				policy.KindsOfScope(s), v1.PolicyRules{MaxRuntime: &seconds}))
		}
		for _, p := range made {
			v1.SetLabel(p, v1.PolicyUserLabel, u.Name)
		}
		if len(made) > 0 {
			personal[u.Name] = made
		}
	}
	return defaults, personal, teams
}

// retierRuntime returns, for the timeout policies an earlier migration bound in allOf.default of a
// config, copies that belong to the default tier of the workspace. The originals may be shared
// between workspaces, so they are left as they are and only unbound from this config.
func retierRuntime(ws *v1.Workspace, cfg *v1.PolicyConfig, existing map[string]*v1.Policy) (replace map[string]*v1.Policy) {
	replace = map[string]*v1.Policy{}
	if cfg == nil || cfg.Spec.AllOf == nil {
		return replace
	}
	tier := v1.PolicyTier{Name: DefaultTierName(ws.Name)}
	for _, name := range cfg.Spec.AllOf.Default {
		p := existing[name]
		if p == nil || p.IsTier() || !strings.HasPrefix(name, MigratedPolicyPrefix) || p.Spec.Rules.MaxRuntime == nil {
			continue
		}
		if rules := policy.SetRules(&p.Spec.Rules); len(rules) != 1 {
			continue
		}
		seconds := *p.Spec.Rules.MaxRuntime
		replace[name] = tierPolicy(PolicyName(ws.Name, "default", strings.TrimPrefix(name, MigratedPolicyPrefix)), ws, tier,
			p.Spec.WorkloadKinds, v1.PolicyRules{MaxRuntime: &seconds})
	}
	return replace
}

// quotaConflicts returns the bound policies a migration would combine with: tiers, and policies
// that set maxResources or teamMaxResources.
func quotaConflicts(names [][]string, existing map[string]*v1.Policy) []string {
	var found []string
	for _, list := range names {
		for _, name := range list {
			p := existing[name]
			if p == nil || slices.Contains(found, name) {
				continue
			}
			if p.IsTier() || p.Spec.Rules.MaxResources != nil || p.Spec.Rules.TeamMaxResources != nil {
				found = append(found, name)
			}
		}
	}
	return found
}

// NewQuotaPlan reads every workspace, Qos, user, config and policy and plans moving the Qos into
// policies: the workspace ceilings become the default tier of the workspace at allOf.default, the
// own ceilings of a user in the workspace become the user's personal policies at oneOf.users, and
// the team totals become teamMaxResources at allOf.teams. The config is marked as migrated for phase
// b. A workspace whose config already binds tiers or resource ceilings, or whose legacy low
// utilization and idle time fields were not migrated yet, is left for a person to resolve.
func NewQuotaPlan(ctx context.Context, c client.Reader, now func() time.Time) (*QuotaPlan, error) {
	if now == nil {
		now = time.Now
	}
	in, err := loadQuotaInputs(ctx, c)
	if err != nil {
		return nil, err
	}
	plan := &QuotaPlan{}
	planned := map[string]bool{}
	// The policies of a workspace are planned once all of them pass: a workspace left for a person
	// leaves no policy behind.
	var pending []*v1.Policy
	add := func(r *Result, p *v1.Policy) {
		r.Policies = append(r.Policies, p.Name)
		if errs := policy.ValidatePolicy(p, policy.ValidateOptions{PhaseB: true}); len(errs) > 0 && r.Error == "" {
			msgs := make([]string, 0, len(errs))
			for _, err := range errs {
				msgs = append(msgs, err.Error())
			}
			r.Error = fmt.Sprintf("Policy %s would be refused: %s; change the Qos by hand", p.Name, strings.Join(msgs, "; "))
		}
		if existing := in.policies[p.Name]; existing != nil {
			if !equality.Semantic.DeepEqual(existing.Spec, p.Spec) && r.Error == "" {
				r.Error = fmt.Sprintf("Policy %s exists with other content", p.Name)
			}
			return
		}
		pending = append(pending, p)
	}
	for i := range in.workspaces {
		ws := &in.workspaces[i]
		if !ws.GetDeletionTimestamp().IsZero() {
			continue
		}
		r := &Result{Workspace: ws.Name, Config: v1.PolicyConfigName(v1.PolicyTargetWorkspace, ws.Name)}
		plan.Results = append(plan.Results, r)
		pending = nil
		cfg := in.configs[r.Config]
		if cfg.MigratedPhase() == v1.PolicyMigratedPhaseB {
			r.Action = "skip"
			r.Notes = append(r.Notes, "already migrated")
			continue
		}
		runtimeInPolicies := cfg != nil && v1.GetAnnotation(cfg, v1.PolicyRuntimeMigratedAtAnnotation) != ""
		defaults, personal, teams := quotaPolicies(ws, in.qos[ws.Name], in.users, runtimeInPolicies)
		replace := map[string]*v1.Policy{}
		if runtimeInPolicies {
			replace = retierRuntime(ws, cfg, in.policies)
		}
		if len(defaults) == 0 && len(personal) == 0 && len(teams) == 0 && len(replace) == 0 {
			r.Action = "skip"
			r.Notes = append(r.Notes, "no Qos ceilings")
			continue
		}
		var updated *v1.PolicyConfig
		if cfg != nil {
			if found := quotaConflicts(boundNames(cfg), in.policies); len(found) > 0 {
				r.Action = "skip"
				r.Error = fmt.Sprintf("%s binds %s, which the Qos would be combined with; move them by hand",
					cfg.Name, strings.Join(found, ", "))
				continue
			}
			updated = cfg.DeepCopy()
			r.Action = "attach"
		} else {
			if legacy, _ := PhaseA(ws); len(legacy) > 0 {
				r.Action = "skip"
				r.Error = "the legacy low utilization and idle time fields are not migrated yet; run phase a first"
				continue
			}
			updated = NewWorkspaceConfig(ws, nil)
			if inherited := clusterBindings(in.configs, ws); inherited != nil {
				if found := quotaConflicts([][]string{inherited.allOf, inherited.oneOf}, in.policies); len(found) > 0 {
					r.Action = "skip"
					r.Error = fmt.Sprintf("%s binds %s, which the Qos would be combined with; move them by hand",
						inherited.config, strings.Join(found, ", "))
					continue
				}
				r.Notes = append(r.Notes, "keeps a copy of the bindings of "+inherited.config+
					"; later changes to it no longer reach this workspace")
				AttachDefault(updated, inherited.allOf...)
				if len(inherited.oneOf) > 0 {
					updated.Spec.OneOf = &v1.PolicyBindings{Default: slices.Clone(inherited.oneOf)}
				}
			}
			r.Action = "create"
		}
		for _, old := range slices.Sorted(maps.Keys(replace)) {
			p := replace[old]
			add(r, p)
			updated.Spec.AllOf.Default = slices.DeleteFunc(updated.Spec.AllOf.Default, func(n string) bool { return n == old })
			AttachDefault(updated, p.Name)
			r.Notes = append(r.Notes, fmt.Sprintf("%s replaced by %s in the default tier", old, p.Name))
		}
		for _, p := range defaults {
			add(r, p)
			AttachDefault(updated, p.Name)
		}
		for _, user := range slices.Sorted(maps.Keys(personal)) {
			if updated.Spec.OneOf == nil {
				updated.Spec.OneOf = &v1.PolicyBindings{}
			}
			if updated.Spec.OneOf.Users == nil {
				updated.Spec.OneOf.Users = map[string][]string{}
			}
			for _, p := range personal[user] {
				add(r, p)
				if !slices.Contains(updated.Spec.OneOf.Users[user], p.Name) {
					updated.Spec.OneOf.Users[user] = append(updated.Spec.OneOf.Users[user], p.Name)
				}
			}
		}
		for _, team := range slices.Sorted(maps.Keys(teams)) {
			p := teams[team]
			add(r, p)
			if updated.Spec.AllOf == nil {
				updated.Spec.AllOf = &v1.PolicyBindings{}
			}
			if updated.Spec.AllOf.Teams == nil {
				updated.Spec.AllOf.Teams = map[string][]string{}
			}
			if !slices.Contains(updated.Spec.AllOf.Teams[team], p.Name) {
				updated.Spec.AllOf.Teams[team] = append(updated.Spec.AllOf.Teams[team], p.Name)
			}
		}
		if r.Error != "" {
			r.Action = "skip"
			continue
		}
		for _, p := range pending {
			if !planned[p.Name] {
				planned[p.Name] = true
				plan.Policies = append(plan.Policies, p)
			}
		}
		MarkMigrated(updated, v1.PolicyMigratedPhaseB, now())
		if r.Action == "create" {
			plan.Create = append(plan.Create, updated)
		} else {
			plan.Update = append(plan.Update, updated)
		}
	}
	return plan, nil
}

// quotaInputs is what the Qos migration and its comparison read.
type quotaInputs struct {
	workspaces []v1.Workspace
	users      []v1.User
	qos        map[string]*v1.Qos
	configs    map[string]*v1.PolicyConfig
	policies   map[string]*v1.Policy
}

func loadQuotaInputs(ctx context.Context, c client.Reader) (*quotaInputs, error) {
	workspaces := &v1.WorkspaceList{}
	if err := c.List(ctx, workspaces); err != nil {
		return nil, err
	}
	users := &v1.UserList{}
	if err := c.List(ctx, users); err != nil {
		return nil, err
	}
	qosList := &v1.QosList{}
	if err := c.List(ctx, qosList); err != nil {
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
	sort.Slice(workspaces.Items, func(i, j int) bool { return workspaces.Items[i].Name < workspaces.Items[j].Name })
	sort.Slice(users.Items, func(i, j int) bool { return users.Items[i].Name < users.Items[j].Name })
	in := &quotaInputs{
		workspaces: workspaces.Items,
		users:      users.Items,
		qos:        map[string]*v1.Qos{},
		configs:    map[string]*v1.PolicyConfig{},
		policies:   map[string]*v1.Policy{},
	}
	for i := range qosList.Items {
		in.qos[qosList.Items[i].Name] = &qosList.Items[i]
	}
	for i := range configs.Items {
		in.configs[configs.Items[i].Name] = &configs.Items[i]
	}
	for i := range policies.Items {
		in.policies[policies.Items[i].Name] = &policies.Items[i]
	}
	return in, nil
}

// Apply creates the planned policies and configs and updates the configs to attach. See Plan.Apply.
func (p *QuotaPlan) Apply(ctx context.Context, c client.Client) int {
	return p.Plan.Apply(ctx, c)
}

// CompareQuota resolves the resource ceilings of every workspace scope and the timeout ceiling of
// every workload kind for every user that has own Qos ceilings in the workspace or is in one of its
// teams with a total, and for a user without either,
// once as they apply now and once from the policies alone, and returns where they differ. With a
// plan the policies are taken as if it were applied. policyRuntime tells that the timeout ceilings
// now apply as with workload.policy_max_runtime_enable, see ResolveRuntime.
func CompareQuota(ctx context.Context, c client.Reader, plan *QuotaPlan, policyRuntime bool) ([]Difference, error) {
	in, err := loadQuotaInputs(ctx, c)
	if err != nil {
		return nil, err
	}
	current := policy.NewIndex(in.workspaces, values(in.configs), values(in.policies))
	if plan != nil {
		for _, p := range plan.Policies {
			in.policies[p.Name] = p
		}
		for _, cfg := range append(slices.Clone(plan.Create), plan.Update...) {
			in.configs[cfg.Name] = cfg
		}
	}
	index := policy.NewIndex(in.workspaces, values(in.configs), values(in.policies))
	var diffs []Difference
	for i := range in.workspaces {
		ws := in.workspaces[i].Name
		q := in.qos[ws]
		e := index.For(ws)
		subjects := []*v1.User{nil}
		for j := range in.users {
			if quotaSubject(&in.users[j], q, ws) {
				subjects = append(subjects, &in.users[j])
			}
		}
		for _, user := range subjects {
			id, subject := "", ws
			if user != nil {
				id, subject = user.Name, ws+" user "+user.Name
			}
			for _, scope := range scopes {
				teams := policy.TeamsOf(user)
				before := qos.Resolve(user, q, ws, string(scope))
				for _, kind := range policy.KindsOfScope(scope) {
					b := before.RuntimeSeconds
					if policyRuntime {
						b, _ = policy.ResolveRuntime(current.For(ws), b, policy.LegacyRuntime(q, user, ws), id, teams, kind)
					}
					if a, _ := e.MaxRuntime(id, teams, kind); seconds(b) != seconds(a) {
						diffs = append(diffs, Difference{subject, kind, policy.RuleMaxRuntime, seconds(b), seconds(a)})
					}
				}
				beforeTeams := qos.ResolveTeams(user, q, ws)
				after, afterTeams := e.Quota(id, teams, string(scope))
				before.RuntimeSeconds, after.RuntimeSeconds = 0, 0
				if b, a := describeLimits(before), describeLimits(after); b != a {
					diffs = append(diffs, Difference{subject, string(scope), policy.RuleMaxResources, b, a})
				}
				if b, a := describeTeams(beforeTeams), describeTeams(afterTeams); b != a {
					diffs = append(diffs, Difference{subject, string(scope), policy.RuleTeamMaxResources, b, a})
				}
			}
		}
	}
	return diffs, nil
}

// values returns the objects a map points to, sorted by name.
func values[T any, P interface {
	*T
	client.Object
}](m map[string]P) []T {
	out := make([]T, 0, len(m))
	for _, name := range slices.Sorted(maps.Keys(m)) {
		out = append(out, *m[name])
	}
	return out
}

// quotaSubject reports whether a user has own Qos ceilings in a workspace or is in a team of it
// with a total.
func quotaSubject(user *v1.User, q *v1.Qos, workspace string) bool {
	if user.Spec.Qos != nil {
		if _, ok := user.Spec.Qos.Workspaces[workspace]; ok {
			return true
		}
	}
	if q == nil {
		return false
	}
	for _, team := range policy.TeamsOf(user) {
		if _, ok := q.Spec.Teams[team]; ok {
			return true
		}
	}
	return false
}

func describeLimits(l qos.Limits) string {
	norm := func(v string) string {
		if v == "0" {
			return ""
		}
		return v
	}
	return fmt.Sprintf("cpu=%s memory=%s gpu=%s", orNone(norm(l.CPU)), orNone(norm(l.Memory)), orNone(norm(l.GPU)))
}

func describeTeams(teams []qos.TeamLimit) string {
	var parts []string
	for _, t := range teams {
		parts = append(parts, fmt.Sprintf("%s(cpu=%s memory=%s gpu=%s)", t.Team, orNone(t.CPU), orNone(t.Memory), orNone(t.GPU)))
	}
	sort.Strings(parts)
	return orNone(strings.Join(parts, " "))
}

// QuotaWritable reports whether the Qos of a workspace and the users' ceilings in it may be written:
// not while the policies decide the quotas, that is with workload.policy_quota_enable on and the
// workspace migrated.
func QuotaWritable(ctx context.Context, c client.Reader, workspace string, quotaFromPolicies bool) (bool, error) {
	if !quotaFromPolicies {
		return true, nil
	}
	cfg := &v1.PolicyConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: v1.PolicyConfigName(v1.PolicyTargetWorkspace, workspace)}, cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	return cfg.MigratedPhase() != v1.PolicyMigratedPhaseB, nil
}

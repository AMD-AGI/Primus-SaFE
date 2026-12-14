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

// PersonalPolicyName returns the name of the personal policy of a user in a workspace that holds
// the user's resource ceiling and timeouts.
func PersonalPolicyName(workspace, user string) string {
	return PolicyName(workspace, user)
}

// TierName returns the name of the shared tier of a cluster that holds the rules: the cluster and
// the content, e.g. crusoe-gpu8-rt6h-cicd12h, so tiers of the same content are one tier.
func TierName(cluster string, r *v1.PolicyRules) string {
	parts := []string{cluster}
	if c := r.MaxResources; c != nil {
		for _, f := range []struct{ name, value string }{{"gpu", c.GPU}, {"cpu", c.CPU}, {"mem", c.Memory}} {
			if f.value != "" {
				parts = append(parts, f.name+f.value)
			}
		}
	}
	common, others := runtimeParts(r.MaxRuntime)
	if common != "" {
		parts = append(parts, "rt"+common)
	}
	for _, scope := range others {
		parts = append(parts, strings.ToLower(scope)+formatSeconds(r.MaxRuntime[scope]))
	}
	return PolicyName(parts...)
}

// tierDisplayName describes the rules of a tier, e.g. "GPU 8 · runtime 6h, CICD 12h".
func tierDisplayName(r *v1.PolicyRules) string {
	var parts []string
	if c := r.MaxResources; c != nil {
		for _, f := range []struct{ name, value string }{{"GPU", c.GPU}, {"CPU", c.CPU}, {"Memory", c.Memory}} {
			if f.value != "" {
				parts = append(parts, f.name+" "+f.value)
			}
		}
	}
	common, others := runtimeParts(r.MaxRuntime)
	var runtime []string
	if common != "" {
		runtime = append(runtime, "runtime "+common)
	}
	for _, scope := range others {
		runtime = append(runtime, scope+" "+formatSeconds(r.MaxRuntime[scope]))
	}
	if len(runtime) > 0 {
		parts = append(parts, strings.Join(runtime, ", "))
	}
	return strings.Join(parts, " · ")
}

// runtimeParts splits timeouts by scope into the value most scopes share, "" when no value is
// shared by two scopes or more, and the scopes with another value, sorted. A shared value is only
// taken when every runtime scope is set: otherwise the name would not tell which scopes it covers,
// and maps that differ by a scope would get the same name.
func runtimeParts(m map[string]int) (string, []string) {
	if len(m) < len(policy.RuntimeScopes()) {
		return "", sortedKeys(m)
	}
	counts := map[int]int{}
	for _, seconds := range m {
		counts[seconds]++
	}
	common, best := 0, 1
	for _, seconds := range slices.Sorted(maps.Keys(counts)) {
		if counts[seconds] > best {
			common, best = seconds, counts[seconds]
		}
	}
	var others []string
	for _, scope := range sortedKeys(m) {
		if best == 1 || m[scope] != common {
			others = append(others, scope)
		}
	}
	if best == 1 {
		return "", others
	}
	return formatSeconds(common), others
}

// formatSeconds writes a timeout in the largest whole unit, e.g. 6h, 90m; -1 is nolimit.
func formatSeconds(seconds int) string {
	switch {
	case seconds == v1.NoLimit:
		return "nolimit"
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%ds", seconds)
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

// quotaRules returns the rules of a tier from a resource ceiling and the Qos timeouts of the known
// scopes that set a ceiling, nil when neither limits anything. A timeout outside the range of a
// policy is kept, so the policy is refused and the workspace left to a person.
func quotaRules(c *v1.ResourceCap, runtime map[string]int) *v1.PolicyRules {
	r := &v1.PolicyRules{MaxResources: c}
	for scope, seconds := range runtime {
		if seconds <= 0 || len(policy.KindsOfScope(v1.WorkspaceScope(scope))) == 0 {
			continue
		}
		if r.MaxRuntime == nil {
			r.MaxRuntime = map[string]int{}
		}
		r.MaxRuntime[scope] = seconds
	}
	if r.MaxResources == nil && len(r.MaxRuntime) == 0 {
		return nil
	}
	return r
}

// mergeCap returns the own ceiling with each dimension it leaves out taken from the workspace
// ceiling, as qos.Resolve does.
func mergeCap(own, ws *v1.ResourceCap) *v1.ResourceCap {
	if own == nil {
		return ws.DeepCopy()
	}
	out := own.DeepCopy()
	if ws != nil {
		for _, f := range []struct {
			out *string
			ws  string
		}{{&out.CPU, ws.CPU}, {&out.Memory, ws.Memory}, {&out.GPU, ws.GPU}} {
			if *f.out == "" {
				*f.out = f.ws
			}
		}
	}
	return out
}

// mergeRuntime returns the workspace timeouts with each scope the own timeouts set taken from them,
// as qos.Resolve does.
func mergeRuntime(own, ws map[string]int) map[string]int {
	out := map[string]int{}
	for _, m := range []map[string]int{ws, own} {
		for scope, seconds := range m {
			if seconds > 0 {
				out[scope] = seconds
			}
		}
	}
	return out
}

// sharedTier returns the tier of a cluster holding the rules, named by its content.
func sharedTier(cluster string, rules v1.PolicyRules) *v1.Policy {
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: TierName(cluster, &rules)},
		Spec:       v1.PolicySpec{Rules: rules},
	}
	v1.SetLabel(p, v1.PolicyTierLabel, v1.TrueStr)
	if cluster != "" {
		v1.SetLabel(p, v1.PolicyTierClusterLabel, cluster)
	}
	v1.SetAnnotation(p, v1.PolicyDisplayNameAnnotation, tierDisplayName(&rules))
	return p
}

// NewPersonalPolicy returns the personal policy of a user in a workspace holding the rules. counted
// marks it with PolicyTeamCountedAnnotation.
func NewPersonalPolicy(workspace, user string, rules v1.PolicyRules, counted bool) *v1.Policy {
	p := &v1.Policy{
		ObjectMeta: metav1.ObjectMeta{Name: PersonalPolicyName(workspace, user)},
		Spec:       v1.PolicySpec{Rules: rules},
	}
	v1.SetLabel(p, v1.PolicyWorkspaceLabel, workspace)
	v1.SetLabel(p, v1.PolicyUserLabel, user)
	if counted {
		v1.SetAnnotation(p, v1.PolicyTeamCountedAnnotation, v1.TrueStr)
	}
	return p
}

// quotaPolicies holds the Qos of one workspace as policies.
type quotaPolicies struct {
	// The tier of the workspace ceilings, bound at allOf.default; nil for none.
	defaultTier *v1.Policy
	// The tier of each user with own ceilings, bound at allOf.users: the workspace ceilings with the
	// user's own in their place. A user whose tier is the default tier is left out.
	users map[string]*v1.Policy
	// The personal policy, bound at oneOf.users, of each user with own resource ceilings who is in
	// a team with a total: it holds the own ceilings, which marks them own, so they are left out of
	// the team totals, see policy.Effective.MaxResources.
	personal map[string]*v1.Policy
	// The team totals, bound at allOf.teams.
	teams map[string]*v1.Policy
}

// newQuotaPolicies returns the policies holding the Qos of a workspace. runtimeInPolicies tells that
// the timeout ceilings of the workspace already moved to policies, so neither the workspace nor the
// users' Qos timeouts apply any more.
func newQuotaPolicies(ws *v1.Workspace, q *v1.Qos, users []v1.User, runtimeInPolicies bool) quotaPolicies {
	out := quotaPolicies{users: map[string]*v1.Policy{}, personal: map[string]*v1.Policy{}, teams: map[string]*v1.Policy{}}
	var wsCap *v1.ResourceCap
	var wsRuntime map[string]int
	if q != nil {
		wsCap = quotaCap(q.Spec.MaxResources)
		if !runtimeInPolicies {
			wsRuntime = q.Spec.MaxRuntime
		}
		for _, team := range slices.Sorted(maps.Keys(q.Spec.Teams)) {
			if c := quotaCap(q.Spec.Teams[team].MaxResources); c != nil {
				p := &v1.Policy{
					ObjectMeta: metav1.ObjectMeta{Name: PolicyName(ws.Name, "team", team)},
					Spec:       v1.PolicySpec{Rules: v1.PolicyRules{TeamMaxResources: c}},
				}
				v1.SetLabel(p, v1.PolicyWorkspaceLabel, ws.Name)
				out.teams[team] = p
			}
		}
	}
	defaults := quotaRules(wsCap, wsRuntime)
	if defaults != nil {
		out.defaultTier = sharedTier(ws.Spec.Cluster, *defaults)
	}
	for i := range users {
		u := &users[i]
		if u.Spec.Qos == nil {
			continue
		}
		scope, ok := u.Spec.Qos.Workspaces[ws.Name]
		if !ok {
			continue
		}
		ownCap := quotaCap(scope.MaxResources)
		var ownRuntime map[string]int
		if !runtimeInPolicies {
			ownRuntime = mergeRuntime(scope.MaxRuntime, nil)
		}
		if ownCap == nil && len(ownRuntime) == 0 {
			continue
		}
		if ownCap != nil && inTeamWithTotal(u, q) {
			out.personal[u.Name] = NewPersonalPolicy(ws.Name, u.Name, v1.PolicyRules{MaxResources: ownCap}, false)
		}
		r := quotaRules(mergeCap(ownCap, wsCap), mergeRuntime(ownRuntime, wsRuntime))
		if r == nil || (defaults != nil && equality.Semantic.DeepEqual(r, defaults)) {
			continue
		}
		out.users[u.Name] = sharedTier(ws.Spec.Cluster, *r)
	}
	return out
}

// inTeamWithTotal reports whether a user is in a team of the workspace Qos that has a total.
func inTeamWithTotal(u *v1.User, q *v1.Qos) bool {
	if q == nil {
		return false
	}
	return slices.ContainsFunc(policy.TeamsOf(u), func(team string) bool {
		return quotaCap(q.Spec.Teams[team].MaxResources) != nil
	})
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
// own ceilings of a user in the workspace a tier at allOf.users, kept own by a personal policy at
// oneOf.users when the user is in a team with a total, and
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
	byName := map[string]*v1.Policy{}
	add := func(r *Result, p *v1.Policy) {
		if prev := byName[p.Name]; prev != nil && !equality.Semantic.DeepEqual(prev.Spec, p.Spec) && r.Error == "" {
			r.Error = fmt.Sprintf("Policy %s is made twice with other content; change the Qos by hand", p.Name)
		}
		byName[p.Name] = p
		if slices.Contains(r.Policies, p.Name) {
			return
		}
		r.Policies = append(r.Policies, p.Name)
		if errs := policy.ValidatePolicy(p, policy.ValidateOptions{PhaseB: true}); len(errs) > 0 && r.Error == "" {
			msgs := make([]string, 0, len(errs))
			for _, err := range errs {
				msgs = append(msgs, err.Error())
			}
			r.Error = fmt.Sprintf("Policy %s would be refused: %s; change the Qos by hand", p.Name, strings.Join(msgs, "; "))
		}
		if existing := in.policies[p.Name]; existing != nil {
			if (!equality.Semantic.DeepEqual(existing.Spec, p.Spec) || existing.IsTier() != p.IsTier()) && r.Error == "" {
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
		made := newQuotaPolicies(ws, in.qos[ws.Name], in.users, runtimeInPolicies)
		if made.defaultTier == nil && len(made.users) == 0 && len(made.personal) == 0 && len(made.teams) == 0 {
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
		if p := made.defaultTier; p != nil {
			add(r, p)
			AttachDefault(updated, p.Name)
		}
		bindUser := func(set **v1.PolicyBindings, user string, p *v1.Policy) {
			add(r, p)
			if *set == nil {
				*set = &v1.PolicyBindings{}
			}
			b := *set
			if b.Users == nil {
				b.Users = map[string][]string{}
			}
			if !slices.Contains(b.Users[user], p.Name) {
				b.Users[user] = append(b.Users[user], p.Name)
			}
		}
		for _, user := range slices.Sorted(maps.Keys(made.users)) {
			bindUser(&updated.Spec.AllOf, user, made.users[user])
		}
		for _, user := range slices.Sorted(maps.Keys(made.personal)) {
			bindUser(&updated.Spec.OneOf, user, made.personal[user])
			r.Notes = append(r.Notes, fmt.Sprintf("user %s keeps a personal policy: own ceilings outside the team totals", user))
		}
		for _, team := range slices.Sorted(maps.Keys(made.teams)) {
			p := made.teams[team]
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

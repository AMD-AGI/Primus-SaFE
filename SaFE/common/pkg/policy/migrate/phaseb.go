/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

// Binding is one policy and the place of a config to bind it at.
type Binding struct {
	Set   policy.Set
	Level policy.Level
	// The team id at LevelTeam, the user id at LevelUser.
	Key    string
	Policy *v1.Policy
}

// PhaseB returns the policies that hold a workspace's Qos resource ceiling and team totals and the
// users' own resource ceilings in it, with where to bind each:
//   - the Qos maxResources under allOf.default;
//   - each team total under allOf.teams[team];
//   - each user's own ceiling, with the dimensions the user leaves unset taken from the Qos, under
//     both oneOf.users[user] and allOf.users[user], so the user is held to exactly that ceiling
//     whether it is above or below the workspace's.
//
// A user who fits the own ceiling is no longer held to any team total, where the Qos exempted
// the user only in the dimensions of the own ceiling; such users are returned as notes. A value
// a policy cannot hold is an error.
func PhaseB(q *v1.Qos, users []v1.User, workspace string) ([]Binding, []string, error) {
	var bindings []Binding
	var notes []string
	var errs []error
	if q != nil {
		if c, err := resourceCap("maxResources", q.Spec.MaxResources, true); err != nil {
			errs = append(errs, err)
		} else if c != nil {
			bindings = append(bindings, Binding{Set: policy.SetAllOf, Level: policy.LevelDefault,
				Policy: NewPolicy(policy.RuleMaxResources, nil, v1.PolicyRules{MaxResources: c})})
		}
		for _, team := range sortedKeys(q.Spec.Teams) {
			c, err := resourceCap(fmt.Sprintf("teams[%s]", team), q.Spec.Teams[team].MaxResources, false)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if c != nil {
				bindings = append(bindings, Binding{Set: policy.SetAllOf, Level: policy.LevelTeam, Key: team,
					Policy: NewPolicy(policy.RuleTeamMaxResources, nil, v1.PolicyRules{TeamMaxResources: c})})
			}
		}
	}
	for i := range users {
		u := &users[i]
		if u.Spec.Qos == nil {
			continue
		}
		own, err := resourceCap(fmt.Sprintf("user %s maxResources", u.Name), u.Spec.Qos.Workspaces[workspace].MaxResources, true)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if own == nil {
			continue
		}
		limits := qos.Resolve(u, q, workspace, "")
		merged := &v1.ResourceCap{CPU: limits.CPU, Memory: limits.Memory, GPU: limits.GPU}
		if _, err = resourceCap(fmt.Sprintf("user %s maxResources", u.Name), merged, true); err != nil {
			errs = append(errs, err)
			continue
		}
		p := NewPolicy(policy.RuleMaxResources, nil, v1.PolicyRules{MaxResources: merged})
		bindings = append(bindings,
			Binding{Set: policy.SetOneOf, Level: policy.LevelUser, Key: u.Name, Policy: p},
			Binding{Set: policy.SetAllOf, Level: policy.LevelUser, Key: u.Name, Policy: p})
		if dims := teamDimsBeyond(q, own); len(dims) > 0 {
			notes = append(notes, fmt.Sprintf("user %s: team totals on %s no longer apply to the user, "+
				"who has an own ceiling", u.Name, strings.Join(dims, ",")))
		}
	}
	return bindings, notes, errors.Join(errs...)
}

// HasPhaseB reports whether a workspace has a Qos resource ceiling or team total, or a user with
// an own resource ceiling in it.
func HasPhaseB(q *v1.Qos, users []v1.User, workspace string) bool {
	if qos.HasLegacyQuota(nil, q, workspace) {
		return true
	}
	for i := range users {
		if qos.HasLegacyQuota(&users[i], nil, workspace) {
			return true
		}
	}
	return false
}

// teamDimsBeyond returns the dimensions some team total of the Qos sets that an own ceiling
// leaves unset.
func teamDimsBeyond(q *v1.Qos, own *v1.ResourceCap) []string {
	if q == nil {
		return nil
	}
	var dims []string
	for _, team := range q.Spec.Teams {
		c := team.MaxResources
		if c == nil {
			continue
		}
		for _, d := range []struct{ name, team, own string }{
			{"cpu", c.CPU, own.CPU}, {"memory", c.Memory, own.Memory}, {"gpu", c.GPU, own.GPU},
		} {
			if isSet(d.team) && !isSet(d.own) && !slices.Contains(dims, d.name) {
				dims = append(dims, d.name)
			}
		}
	}
	slices.Sort(dims)
	return dims
}

// resourceCap returns a legacy ceiling as a policy holds it: blank and "0" dimensions, which the
// Qos treats as unset, are dropped, and nil is returned when none is left.
func resourceCap(path string, c *v1.ResourceCap, noLimit bool) (*v1.ResourceCap, error) {
	if c == nil {
		return nil, nil
	}
	out := &v1.ResourceCap{}
	for _, d := range []struct {
		value string
		to    *string
	}{{c.CPU, &out.CPU}, {c.Memory, &out.Memory}, {c.GPU, &out.GPU}} {
		if v := strings.TrimSpace(d.value); isSet(v) {
			*d.to = v
		}
	}
	if *out == (v1.ResourceCap{}) {
		return nil, nil
	}
	if err := policy.ValidateResourceCap(path, out, noLimit); err != nil {
		return nil, err
	}
	return out, nil
}

// isSet reports whether a legacy value limits; blank and "0" are unset.
func isSet(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "0"
}

// Bind binds a policy at one place of a config, keeping what is bound. It reports whether the
// config changed.
func Bind(c *v1.PolicyConfig, b Binding) bool {
	bindings := &c.Spec.AllOf
	if b.Set == policy.SetOneOf {
		bindings = &c.Spec.OneOf
	}
	if *bindings == nil {
		*bindings = &v1.PolicyBindings{}
	}
	var list *[]string
	switch b.Level {
	case policy.LevelDefault:
		list = &(*bindings).Default
	case policy.LevelTeam, policy.LevelUser:
		entries := &(*bindings).Teams
		if b.Level == policy.LevelUser {
			entries = &(*bindings).Users
		}
		if *entries == nil {
			*entries = map[string][]string{}
		}
		names := (*entries)[b.Key]
		if slices.Contains(names, b.Policy.Name) {
			return false
		}
		(*entries)[b.Key] = append(names, b.Policy.Name)
		return true
	}
	if slices.Contains(*list, b.Policy.Name) {
		return false
	}
	*list = append(*list, b.Policy.Name)
	return true
}

// compareQuota compares what holds the requests of a member of a workspace: one without an own
// ceiling or team, one in each team of the Qos, and each user with an own ceiling, as the Qos
// decides alone and as policy.QuotaOf decides.
func compareQuota(after *policy.Effective, q *v1.Qos, users []v1.User, workspace string) []Difference {
	var diffs []Difference
	check := func(subject string, user *v1.User, teams []string, legacyTeams []qos.TeamLimit) {
		legacy := describeQuota(qos.Quota{Users: limitsList(qos.Resolve(user, q, workspace, "")), Teams: legacyTeams})
		if !(!qos.HasLegacyQuota(user, q, workspace) || policy.QuotaMigrated(after)) {
			return
		}
		id := ""
		if user != nil {
			id = user.Name
		}
		if now := describeQuota(after.Quota(id, teams)); now != legacy {
			diffs = append(diffs, Difference{subject, "*", policy.RuleMaxResources, legacy, now})
		}
	}
	check(workspace, nil, nil, nil)
	if q != nil {
		for _, team := range sortedKeys(q.Spec.Teams) {
			c, _ := resourceCap("", q.Spec.Teams[team].MaxResources, false)
			var totals []qos.TeamLimit
			if c != nil {
				totals = []qos.TeamLimit{{Team: team, CPU: c.CPU, Memory: c.Memory, GPU: c.GPU}}
			}
			check(workspace+" team "+team, nil, []string{team}, totals)
		}
	}
	for i := range users {
		if !qos.HasLegacyQuota(&users[i], nil, workspace) {
			continue
		}
		check(workspace+" user "+users[i].Name, &users[i], qos.RecordedTeams(&users[i]),
			qos.ResolveTeams(&users[i], q, workspace))
	}
	return diffs
}

func limitsList(l qos.Limits) []qos.Limits {
	if !l.HasResource() {
		return nil
	}
	return []qos.Limits{{CPU: l.CPU, Memory: l.Memory, GPU: l.GPU}}
}

// describeQuota prints what a quota allows. Ceilings that all must fit are one ceiling. A oneOf
// ceiling that holds everything the others allow is the only ceiling, with no team totals.
func describeQuota(q qos.Quota) string {
	user := qos.Limits{}
	for _, l := range q.Users {
		user = qos.Limits{CPU: lower(user.CPU, l.CPU), Memory: lower(user.Memory, l.Memory), GPU: lower(user.GPU, l.GPU)}
	}
	if len(q.OneOf) == 1 && allowsAll(q.OneOf[0], user) {
		return "user{" + describeLimits(q.OneOf[0]) + "}"
	}
	teams := make([]string, 0, len(q.Teams))
	for _, t := range q.Teams {
		if d := describeLimits(qos.Limits{CPU: t.CPU, Memory: t.Memory, GPU: t.GPU}); d != "" {
			teams = append(teams, t.Team+"{"+d+"}")
		}
	}
	slices.Sort(teams)
	s := "user{" + describeLimits(user) + "}"
	if len(teams) > 0 {
		s += " teams" + fmt.Sprint(teams)
	}
	if len(q.OneOf) > 0 {
		oneOf := make([]string, 0, len(q.OneOf))
		for _, l := range q.OneOf {
			oneOf = append(oneOf, "{"+describeLimits(l)+"}")
		}
		s += " oneOf" + fmt.Sprint(oneOf)
	}
	return s
}

func describeLimits(l qos.Limits) string {
	var parts []string
	for _, d := range []struct{ name, value string }{{"cpu", l.CPU}, {"memory", l.Memory}, {"gpu", l.GPU}} {
		if q, ok := quantity(d.value); ok {
			parts = append(parts, d.name+"="+q.String())
		}
	}
	return strings.Join(parts, ",")
}

// allowsAll reports whether a ceiling allows every request another allows.
func allowsAll(outer, inner qos.Limits) bool {
	for _, d := range [][2]string{{inner.CPU, outer.CPU}, {inner.Memory, outer.Memory}, {inner.GPU, outer.GPU}} {
		o, limited := quantity(d[1])
		if !limited {
			continue
		}
		i, ok := quantity(d[0])
		if !ok || i.Cmp(o) > 0 {
			return false
		}
	}
	return true
}

// lower returns the stricter of two values of a dimension; unset and -1 do not limit.
func lower(a, b string) string {
	qa, okA := quantity(a)
	qb, okB := quantity(b)
	switch {
	case !okA:
		return b
	case !okB:
		return a
	case qb.Cmp(qa) < 0:
		return b
	}
	return a
}

// quantity parses a limiting value; unset, "0", "-1" and values that do not parse do not limit.
func quantity(v string) (resource.Quantity, bool) {
	v = strings.TrimSpace(v)
	if !isSet(v) || v == v1.NoLimitStr {
		return resource.Quantity{}, false
	}
	q, err := resource.ParseQuantity(v)
	return q, err == nil
}

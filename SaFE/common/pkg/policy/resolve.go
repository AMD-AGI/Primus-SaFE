/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// RuleBounds returns the policies that decide a rule for a user in the given teams and a workload
// kind, split by set.
//
// allOf holds every policy of allOf that sets the rule and is not a tier, plus the one tier the user
// gets for the rule: the tier bound at oneOf.users when it sets the rule, else the tier of allOf at
// the most specific level that sets it, a team over the default, the most generous of several teams.
// oneOf holds the policies of oneOf that set the rule and are not tiers, e.g. privileges.
func (e *Effective) RuleBounds(user string, teams []string, kind, rule string) (allOf, oneOf []Bound) {
	matchedAllOf, matchedOneOf := e.Matched(user, teams, kind)
	matchedAllOf, matchedOneOf = WithRule(matchedAllOf, rule, kind), WithRule(matchedOneOf, rule, kind)
	var personal, defaults, teamTiers []Bound
	for _, b := range matchedOneOf {
		switch {
		case b.Policy.IsTier() && b.Level == LevelUser:
			personal = append(personal, b)
		case !b.Policy.IsTier():
			oneOf = append(oneOf, b)
		}
	}
	for _, b := range matchedAllOf {
		switch {
		case !b.Policy.IsTier():
			allOf = append(allOf, b)
		case b.Level == LevelTeam:
			teamTiers = append(teamTiers, b)
		case b.Level == LevelDefault:
			defaults = append(defaults, b)
		}
	}
	switch {
	case len(personal) > 0:
		allOf = append(allOf, personal...)
	case len(teamTiers) > 0:
		allOf = append(allOf, mostGenerous(teamTiers, rule))
	default:
		allOf = append(allOf, defaults...)
	}
	return allOf, oneOf
}

// mostGenerous returns the bound whose value of the rule lets the most through. Of equal values, and
// for low utilization rules that all check, the first wins.
func mostGenerous(bounds []Bound, rule string) Bound {
	best := bounds[0]
	for _, b := range bounds[1:] {
		if moreGenerous(&b.Policy.Spec.Rules, &best.Policy.Spec.Rules, rule) {
			best = b
		}
	}
	return best
}

// moreGenerous reports whether rule a lets more through than rule b.
func moreGenerous(a, b *v1.PolicyRules, rule string) bool {
	switch rule {
	case RuleMaxRuntime:
		return compareNoLimit(*a.MaxRuntime == v1.NoLimit, *b.MaxRuntime == v1.NoLimit, *a.MaxRuntime > *b.MaxRuntime)
	case RuleIdleTime:
		da, errA := time.ParseDuration(a.IdleTime)
		db, errB := time.ParseDuration(b.IdleTime)
		return compareNoLimit(a.IdleTime == v1.NoLimitStr, b.IdleTime == v1.NoLimitStr, errA == nil && (errB != nil || da > db))
	case RuleLowUtilization:
		return a.LowUtilization.Disabled && !b.LowUtilization.Disabled
	case RuleMaxResources:
		for _, dim := range resourceDims {
			va, vb := dim(a.MaxResources), dim(b.MaxResources)
			if c := compareCap(va, vb); c != 0 {
				return c > 0
			}
		}
	}
	return false
}

// compareNoLimit decides between two values where either may be no limit, falling back to greater.
func compareNoLimit(aNone, bNone, greater bool) bool {
	switch {
	case aNone:
		return !bNone
	case bNone:
		return false
	default:
		return greater
	}
}

// resourceDims read the GPU, CPU and memory ceilings of a cap, in the order they are compared.
var resourceDims = []func(*v1.ResourceCap) string{
	func(c *v1.ResourceCap) string { return capField(c, "gpu") },
	func(c *v1.ResourceCap) string { return capField(c, "cpu") },
	func(c *v1.ResourceCap) string { return capField(c, "memory") },
}

// capField returns one field of a cap, "" when the cap is nil.
func capField(c *v1.ResourceCap, name string) string {
	if c == nil {
		return ""
	}
	switch name {
	case "gpu":
		return c.GPU
	case "cpu":
		return c.CPU
	default:
		return c.Memory
	}
}

// compareCap compares two ceilings of one dimension: 1 when a lets more through, -1 when b does.
// "" and "-1" are no ceiling; an invalid quantity lets nothing through.
func compareCap(a, b string) int {
	aNone, bNone := a == "" || a == v1.NoLimitStr, b == "" || b == v1.NoLimitStr
	switch {
	case aNone && bNone:
		return 0
	case aNone:
		return 1
	case bNone:
		return -1
	}
	qa, errA := resource.ParseQuantity(a)
	qb, errB := resource.ParseQuantity(b)
	switch {
	case errA != nil && errB != nil:
		return 0
	case errA != nil:
		return -1
	case errB != nil:
		return 1
	}
	return qa.Cmp(qb)
}

// ResourceCeiling is the resource ceiling of one user in one workspace. An empty field is not
// limited. Each field names the policy it comes from, nil when it is not limited.
type ResourceCeiling struct {
	CPU, Memory, GPU          string
	CPUBy, MemoryBy, GPUBy    *Bound
	OwnCPU, OwnMemory, OwnGPU bool
}

// MaxResources returns the resource ceiling of a user: per dimension the smallest in allOf, raised
// to the largest in oneOf, see RuleBounds; -1 in oneOf lifts it. A dimension set by the user's own
// tier at oneOf.users is marked own: the team totals leave it to that ceiling, as with the Qos.
func (e *Effective) MaxResources(user string, teams []string) ResourceCeiling {
	allOf, oneOf := e.RuleBounds(user, teams, "", RuleMaxResources)
	var out ResourceCeiling
	for _, d := range []struct {
		name  string
		value *string
		by    **Bound
		own   *bool
	}{
		{"cpu", &out.CPU, &out.CPUBy, &out.OwnCPU},
		{"memory", &out.Memory, &out.MemoryBy, &out.OwnMemory},
		{"gpu", &out.GPU, &out.GPUBy, &out.OwnGPU},
	} {
		var smallest *Bound
		for i := range allOf {
			v := capField(allOf[i].Policy.Spec.Rules.MaxResources, d.name)
			if v != "" && allOf[i].Policy.IsTier() && allOf[i].Set == SetOneOf {
				*d.own = true
			}
			if v == "" || v == v1.NoLimitStr {
				continue
			}
			if smallest == nil || compareCap(v, capField(smallest.Policy.Spec.Rules.MaxResources, d.name)) < 0 {
				smallest = &allOf[i]
			}
		}
		if smallest == nil {
			continue
		}
		best := smallest
		for i := range oneOf {
			v := capField(oneOf[i].Policy.Spec.Rules.MaxResources, d.name)
			if v == "" {
				continue
			}
			if v == v1.NoLimitStr {
				best = nil
				break
			}
			if compareCap(v, capField(best.Policy.Spec.Rules.MaxResources, d.name)) > 0 {
				best = &oneOf[i]
			}
		}
		if best == nil {
			continue
		}
		*d.value, *d.by = capField(best.Policy.Spec.Rules.MaxResources, d.name), best
	}
	return out
}

// TeamTotal is the total ceiling of one team the user is in, summed over its members. An empty
// field is not limited.
type TeamTotal struct {
	Team                   string
	CPU, Memory, GPU       string
	CPUBy, MemoryBy, GPUBy *Bound
}

// TeamTotals returns the totals of the user's teams: per team and dimension the smallest
// teamMaxResources bound at allOf.teams. A dimension of the user's own ceiling, see MaxResources,
// is left to that ceiling. A team with no dimension left is dropped.
func (e *Effective) TeamTotals(user string, teams []string, own ResourceCeiling) []TeamTotal {
	allOf, _ := e.Matched(user, teams, "")
	allOf = WithRule(allOf, RuleTeamMaxResources, "")
	byTeam := map[string]*TeamTotal{}
	var order []string
	for i := range allOf {
		b := &allOf[i]
		if b.Level != LevelTeam {
			continue
		}
		t := byTeam[b.Key]
		if t == nil {
			t = &TeamTotal{Team: b.Key}
			byTeam[b.Key] = t
			order = append(order, b.Key)
		}
		cap := b.Policy.Spec.Rules.TeamMaxResources
		for _, d := range []struct {
			value *string
			by    **Bound
			v     string
			own   bool
		}{
			{&t.CPU, &t.CPUBy, cap.CPU, own.OwnCPU},
			{&t.Memory, &t.MemoryBy, cap.Memory, own.OwnMemory},
			{&t.GPU, &t.GPUBy, cap.GPU, own.OwnGPU},
		} {
			if d.v == "" || d.own {
				continue
			}
			if *d.value == "" || compareCap(d.v, *d.value) < 0 {
				*d.value, *d.by = d.v, b
			}
		}
	}
	var out []TeamTotal
	for _, team := range order {
		if t := byTeam[team]; t.CPU != "" || t.Memory != "" || t.GPU != "" {
			out = append(out, *t)
		}
	}
	return out
}

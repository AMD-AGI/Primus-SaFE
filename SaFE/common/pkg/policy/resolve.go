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
// gets for the rule: the user's personal policies when they set the rule, else the tier bound at
// oneOf.users when it sets the rule, else the tier of allOf at the most specific level that sets it,
// a team over the default, the most generous of several teams.
// oneOf holds the policies of oneOf that set the rule and are not tiers, e.g. privileges.
//
// Low utilization checks of several teams cannot be ordered in general: when none of them is
// disabled, one stays in allOf and the others go to oneOf, so a workload is idle only when every
// team's tier finds it idle. The one in allOf decides what happens to an idle workload, so it is the
// one that acts last: in dry run before enforced, then the longer notice.
func (e *Effective) RuleBounds(user string, teams []string, kind, rule string) (allOf, oneOf []Bound) {
	matchedAllOf, matchedOneOf := e.Matched(user, teams, kind)
	matchedAllOf, matchedOneOf = WithRule(matchedAllOf, rule, kind), WithRule(matchedOneOf, rule, kind)
	var alternatives func(best *Bound) bool
	if rule == RuleLowUtilization {
		alternatives = func(best *Bound) bool { return !best.Policy.Spec.Rules.LowUtilization.Disabled }
	}
	return tierOverride(matchedAllOf, matchedOneOf, func(*Bound) bool { return true },
		func(a, b *Bound) bool { return moreGenerous(&a.Policy.Spec.Rules, &b.Policy.Spec.Rules, rule, kind) }, alternatives)
}

// tierOverride keeps, of the matched policies that set a value (has), those that decide it: in allOf
// the policies that are not tiers and the one tier the user gets, in oneOf the policies that are not
// tiers. See RuleBounds. generous reports whether a lets more through than b. When alternatives,
// if not nil, holds for the most generous of several team tiers, the other team tiers go to oneOf.
func tierOverride(matchedAllOf, matchedOneOf []Bound, has func(*Bound) bool,
	generous func(a, b *Bound) bool, alternatives func(best *Bound) bool) (allOf, oneOf []Bound) {
	var personal, chosen, defaults, teamTiers []Bound
	for i := range matchedOneOf {
		b := matchedOneOf[i]
		switch {
		case !has(&b):
		case b.Policy.IsPersonal() && b.Level == LevelUser:
			personal = append(personal, b)
		case b.Policy.IsTier() && b.Level == LevelUser:
			chosen = append(chosen, b)
		case !b.Policy.IsTier():
			oneOf = append(oneOf, b)
		}
	}
	for i := range matchedAllOf {
		b := matchedAllOf[i]
		switch {
		case !has(&b):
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
	case len(chosen) > 0:
		allOf = append(allOf, chosen...)
	case len(teamTiers) > 0:
		best := 0
		for i := 1; i < len(teamTiers); i++ {
			if generous(&teamTiers[i], &teamTiers[best]) {
				best = i
			}
		}
		allOf = append(allOf, teamTiers[best])
		if alternatives != nil && alternatives(&teamTiers[best]) {
			for i := range teamTiers {
				if i != best {
					oneOf = append(oneOf, teamTiers[i])
				}
			}
		}
	default:
		allOf = append(allOf, defaults...)
	}
	return allOf, oneOf
}

// moreGenerous reports whether rule a lets more through than rule b for a workload kind.
func moreGenerous(a, b *v1.PolicyRules, rule, kind string) bool {
	switch rule {
	case RuleMaxRuntime:
		va, _ := RuntimeOf(a, kind)
		vb, _ := RuntimeOf(b, kind)
		return compareNoLimit(va == v1.NoLimit, vb == v1.NoLimit, va > vb)
	case RuleIdleTime:
		da, errA := time.ParseDuration(a.IdleTime)
		db, errB := time.ParseDuration(b.IdleTime)
		return compareNoLimit(a.IdleTime == v1.NoLimitStr, b.IdleTime == v1.NoLimitStr, errA == nil && (errB != nil || da > db))
	case RuleLowUtilization:
		la, lb := a.LowUtilization, b.LowUtilization
		switch {
		case la.Disabled != lb.Disabled:
			return la.Disabled
		case la.DryRun != lb.DryRun:
			return la.DryRun
		}
		return noticeOf(la) > noticeOf(lb)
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

// noticeOf returns the notice a low utilization policy gives before stopping a workload, 0 for none.
func noticeOf(p *v1.LowUtilizationPolicy) time.Duration {
	d, err := time.ParseDuration(p.NotifyBefore)
	if err != nil || d < 0 {
		return 0
	}
	return d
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

// MaxResources returns the resource ceiling of a user. Each dimension is decided on its own, as with
// the Qos: the tier override of RuleBounds applies per dimension, then the smallest in allOf, raised
// to the largest in oneOf; -1 in oneOf lifts it. A dimension set by the user's personal policies is
// marked own, unless a workspace manager set them (PolicyTeamCountedAnnotation): the team totals
// leave it to that ceiling, as with a personal Qos. A tier chosen at oneOf.users is not own.
func (e *Effective) MaxResources(user string, teams []string) ResourceCeiling {
	matchedAllOf, matchedOneOf := e.Matched(user, teams, "")
	matchedAllOf = WithRule(matchedAllOf, RuleMaxResources, "")
	matchedOneOf = WithRule(matchedOneOf, RuleMaxResources, "")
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
		field := func(b *Bound) string { return capField(b.Policy.Spec.Rules.MaxResources, d.name) }
		allOf, oneOf := tierOverride(matchedAllOf, matchedOneOf,
			func(b *Bound) bool { return field(b) != "" },
			func(a, b *Bound) bool { return compareCap(field(a), field(b)) > 0 }, nil)
		var smallest *Bound
		for i := range allOf {
			v := field(&allOf[i])
			if p := allOf[i].Policy; p.IsPersonal() && allOf[i].Set == SetOneOf &&
				v1.GetAnnotation(p, v1.PolicyTeamCountedAnnotation) != v1.TrueStr {
				*d.own = true
			}
			if v == v1.NoLimitStr {
				continue
			}
			if smallest == nil || compareCap(v, field(smallest)) < 0 {
				smallest = &allOf[i]
			}
		}
		if smallest == nil {
			continue
		}
		best := smallest
		for i := range oneOf {
			v := field(&oneOf[i])
			if v == v1.NoLimitStr {
				best = nil
				break
			}
			if compareCap(v, field(best)) > 0 {
				best = &oneOf[i]
			}
		}
		if best != nil {
			*d.value, *d.by = field(best), best
		}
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

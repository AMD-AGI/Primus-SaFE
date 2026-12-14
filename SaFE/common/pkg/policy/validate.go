/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	MaxLowUtilizationRules = 5
	// MaxObjectBytes keeps one config well below the etcd object limit.
	MaxObjectBytes = 512 * 1024
	MinMaxRuntime  = 60
	MaxMaxRuntime  = 30 * 24 * 3600
	MinIdleTime    = time.Minute
	// MaxWorkloadMaxNodes also bounds the packing work of one admission check.
	MaxWorkloadMaxNodes = 10000
)

// ValidateOptions selects what may be used.
type ValidateOptions struct {
	// Allows the rules, teams and users that phase b releases.
	PhaseB bool
	// Allows the maxRuntime rule.
	MaxRuntime bool
}

// allows reports whether a rule may be set.
func (o ValidateOptions) allows(rule *Rule) bool {
	switch {
	case rule.Name == RuleMaxRuntime:
		return o.MaxRuntime || o.PhaseB
	case rule.Phase == v1.PolicyMigratedPhaseB:
		return o.PhaseB
	default:
		return true
	}
}

// ValidatePolicy checks a policy on its own and returns one error per problem, each prefixed by
// its field path.
func ValidatePolicy(p *v1.Policy, opts ValidateOptions) []error {
	var errs []error
	spec := &p.Spec
	seen := map[string]bool{}
	for i, kind := range spec.WorkloadKinds {
		path := fmt.Sprintf("spec.workloadKinds[%d]", i)
		switch {
		case !IsKnownKind(kind):
			errs = append(errs, fmt.Errorf("%s: unknown workload kind %q, supported: [%s]", path, kind, strings.Join(Kinds(), ", ")))
		case seen[kind]:
			errs = append(errs, fmt.Errorf("%s: %s is repeated", path, kind))
		}
		seen[kind] = true
	}
	errs = append(errs, validateKind(p)...)
	set := SetRules(&spec.Rules)
	if len(set) == 0 {
		errs = append(errs, fmt.Errorf("spec.rules: set at least one rule"))
	}
	for _, rule := range set {
		path := "spec.rules." + rule.Name
		if !opts.allows(rule) {
			errs = append(errs, fmt.Errorf("%s: not supported yet", path))
			continue
		}
		if rule.AllKinds && len(spec.WorkloadKinds) > 0 {
			errs = append(errs, fmt.Errorf("%s: applies to every workload kind, remove workloadKinds", path))
		}
		if len(rule.Kinds) > 0 && len(spec.WorkloadKinds) > 0 && !slices.ContainsFunc(spec.WorkloadKinds, rule.AppliesTo) {
			errs = append(errs, fmt.Errorf("%s: applies only to [%s], none of which is in workloadKinds",
				path, strings.Join(rule.Kinds, ", ")))
		}
	}
	r := &spec.Rules
	if r.LowUtilization != nil {
		if r.LowUtilization.Disabled {
			if !lowUtilOnlyDisabled(r.LowUtilization) {
				errs = append(errs, fmt.Errorf("spec.rules.lowUtilization: disabled must be the only field"))
			}
		} else {
			errs = append(errs, ValidateLowUtilization("spec.rules.lowUtilization", r.LowUtilization, false)...)
		}
	}
	if r.IdleTime != "" && r.IdleTime != v1.NoLimitStr {
		if d, err := time.ParseDuration(r.IdleTime); err != nil {
			errs = append(errs, fmt.Errorf("spec.rules.idleTime: invalid duration %q: %v", r.IdleTime, err))
		} else if d < MinIdleTime {
			errs = append(errs, fmt.Errorf("spec.rules.idleTime: must be at least %s, or -1, got %s", MinIdleTime, r.IdleTime))
		}
	}
	for _, scope := range sortedKeys(r.MaxRuntime) {
		path, seconds := fmt.Sprintf("spec.rules.maxRuntime[%s]", scope), r.MaxRuntime[scope]
		kinds := KindsOfScope(v1.WorkspaceScope(scope))
		switch {
		case len(kinds) == 0:
			errs = append(errs, fmt.Errorf("%s: unknown workload scope %q, supported: [%s]",
				path, scope, strings.Join(RuntimeScopes(), ", ")))
		case len(spec.WorkloadKinds) > 0 && !slices.ContainsFunc(kinds, func(k string) bool { return slices.Contains(spec.WorkloadKinds, k) }):
			errs = append(errs, fmt.Errorf("%s: none of the kinds of %s is in workloadKinds", path, scope))
		}
		if seconds != v1.NoLimit && (seconds < MinMaxRuntime || seconds > MaxMaxRuntime) {
			errs = append(errs, fmt.Errorf("%s: must be between %d and %d seconds, or -1, got %d",
				path, MinMaxRuntime, MaxMaxRuntime, seconds))
		}
	}
	if r.WorkloadMaxNodes != nil && (*r.WorkloadMaxNodes < 1 || *r.WorkloadMaxNodes > MaxWorkloadMaxNodes) {
		errs = append(errs, fmt.Errorf("spec.rules.workloadMaxNodes: must be between 1 and %d, got %d",
			MaxWorkloadMaxNodes, *r.WorkloadMaxNodes))
	}
	if opts.PhaseB {
		if r.MaxResources != nil {
			errs = append(errs, validateCap("spec.rules.maxResources", r.MaxResources, true)...)
		}
		if r.TeamMaxResources != nil {
			errs = append(errs, validateCap("spec.rules.teamMaxResources", r.TeamMaxResources, false)...)
		}
	}
	return errs
}

// ValidateConfig checks a config and the placement of the policies it binds. lookup returns a
// policy by name, or nil when it does not exist.
func ValidateConfig(c *v1.PolicyConfig, lookup func(string) *v1.Policy, opts ValidateOptions) []error {
	var errs []error
	spec := &c.Spec
	if want := v1.PolicyConfigName(spec.Target.Kind, spec.Target.Name); c.Name != want {
		errs = append(errs, fmt.Errorf("metadata.name: must be %q for target %s %s", want, spec.Target.Kind, spec.Target.Name))
	}
	cluster := spec.Target.Kind == v1.PolicyTargetCluster
	switch spec.Target.Kind {
	case v1.PolicyTargetCluster, v1.PolicyTargetWorkspace:
	default:
		errs = append(errs, fmt.Errorf("spec.target.kind: must be %s or %s",
			v1.PolicyTargetCluster, v1.PolicyTargetWorkspace))
	}
	if spec.Target.Name == "" {
		errs = append(errs, fmt.Errorf("spec.target.name: required"))
	}
	for _, s := range []struct {
		set      Set
		bindings *v1.PolicyBindings
	}{{SetAllOf, spec.AllOf}, {SetOneOf, spec.OneOf}} {
		b := s.bindings
		if b == nil {
			continue
		}
		prefix := "spec." + string(s.set)
		errs = append(errs, validateList(prefix+".default", b.Default, Bound{Set: s.set, Level: LevelDefault}, spec.Target, lookup)...)
		for _, level := range []struct {
			name    string
			level   Level
			entries map[string][]string
		}{{"teams", LevelTeam, b.Teams}, {"users", LevelUser, b.Users}} {
			if len(level.entries) == 0 {
				continue
			}
			path := prefix + "." + level.name
			switch {
			case cluster:
				errs = append(errs, fmt.Errorf("%s: not allowed in a cluster config", path))
				continue
			case !opts.PhaseB:
				errs = append(errs, fmt.Errorf("%s: not supported yet", path))
				continue
			}
			for _, key := range sortedKeys(level.entries) {
				entryPath := fmt.Sprintf("%s[%s]", path, key)
				if len(level.entries[key]) == 0 {
					errs = append(errs, fmt.Errorf("%s: empty, remove it", entryPath))
					continue
				}
				errs = append(errs, validateList(entryPath, level.entries[key],
					Bound{Set: s.set, Level: level.level, Key: key}, spec.Target, lookup)...)
			}
		}
	}
	if data, err := json.Marshal(c); err == nil && len(data) > MaxObjectBytes {
		errs = append(errs, fmt.Errorf("the config is %d bytes, at most %d", len(data), MaxObjectBytes))
	}
	return errs
}

// validateList checks one list of policy names bound at a place, the set, level and key, of the
// config of a target.
func validateList(prefix string, names []string, place Bound, target v1.PolicyTarget, lookup func(string) *v1.Policy) []error {
	var errs []error
	var bound []*v1.Policy
	seen := map[string]bool{}
	for i, name := range names {
		path := fmt.Sprintf("%s[%d]", prefix, i)
		if seen[name] {
			errs = append(errs, fmt.Errorf("%s: %s is repeated", path, name))
			continue
		}
		seen[name] = true
		p := lookup(name)
		if p == nil {
			errs = append(errs, fmt.Errorf("%s: Policy %s does not exist", path, name))
			continue
		}
		errs = append(errs, PlacementErrors(path, p, place, target)...)
		bound = append(bound, p)
	}
	if err := positionError(prefix, bound); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// PlacementErrors reports why a policy may not be bound at a place, the set, level and key, of the
// config of a target.
func PlacementErrors(path string, p *v1.Policy, place Bound, target v1.PolicyTarget) []error {
	errs := kindPlacementErrors(path, p, place, target)
	for _, rule := range SetRules(&p.Spec.Rules) {
		if !rule.Allows(place.Set, place.Level) {
			errs = append(errs, fmt.Errorf("%s: Policy %s sets %s, which may not be bound at %s in %s",
				path, p.Name, rule.Name, place.Level, place.Set))
		}
	}
	return errs
}

// Placements returns every place a config binds the named policy.
func Placements(c *v1.PolicyConfig, policy string) []Bound {
	var places []Bound
	for _, s := range []struct {
		set      Set
		bindings *v1.PolicyBindings
	}{{SetAllOf, c.Spec.AllOf}, {SetOneOf, c.Spec.OneOf}} {
		b := s.bindings
		if b == nil {
			continue
		}
		if slices.Contains(b.Default, policy) {
			places = append(places, Bound{Set: s.set, Level: LevelDefault})
		}
		for _, team := range sortedKeys(b.Teams) {
			if slices.Contains(b.Teams[team], policy) {
				places = append(places, Bound{Set: s.set, Level: LevelTeam, Key: team})
			}
		}
		for _, user := range sortedKeys(b.Users) {
			if slices.Contains(b.Users[user], policy) {
				places = append(places, Bound{Set: s.set, Level: LevelUser, Key: user})
			}
		}
	}
	return places
}

func lowUtilOnlyDisabled(lu *v1.LowUtilizationPolicy) bool {
	return lu.Threshold == 0 && lu.Window == "" && len(lu.Rules) == 0 && lu.Mode == "" &&
		lu.GracePeriod == "" && lu.NotifyBefore == "" && lu.Cooldown == "" && !lu.DryRun
}

// ValidateLowUtilization checks one low utilization policy. legacy allows the single threshold
// and window of the workspace field, which a Policy does not accept.
func ValidateLowUtilization(prefix string, p *v1.LowUtilizationPolicy, legacy bool) []error {
	var errs []error
	single := p.Threshold != 0 || p.Window != ""
	switch {
	case p.Disabled:
		errs = append(errs, fmt.Errorf("%s: disabled is only allowed in a Policy", prefix))
	case single && !legacy:
		errs = append(errs, fmt.Errorf("%s: threshold and window are not allowed, use rules", prefix))
	case single && len(p.Rules) > 0:
		errs = append(errs, fmt.Errorf("%s: set either rules or the legacy threshold and window, not both", prefix))
	case single:
		_, ruleErrs := validateLowUtilizationRule(prefix, v1.LowUtilizationRule{Threshold: p.Threshold, Window: p.Window})
		errs = append(errs, ruleErrs...)
	case len(p.Rules) == 0 && legacy:
		errs = append(errs, fmt.Errorf("%s: set at least one rule or the legacy threshold and window", prefix))
	case len(p.Rules) == 0:
		errs = append(errs, fmt.Errorf("%s: set at least one rule", prefix))
	}
	if len(p.Rules) > MaxLowUtilizationRules {
		errs = append(errs, fmt.Errorf("%s: at most %d rules, got %d", prefix, MaxLowUtilizationRules, len(p.Rules)))
	}
	windows := make(map[time.Duration]int, len(p.Rules))
	for i, rule := range p.Rules {
		rulePrefix := fmt.Sprintf("%s.rules[%d]", prefix, i)
		window, ruleErrs := validateLowUtilizationRule(rulePrefix, rule)
		errs = append(errs, ruleErrs...)
		if window == 0 {
			continue
		}
		if first, ok := windows[window]; ok {
			errs = append(errs, fmt.Errorf("%s: window %s repeats the window of rules[%d]", rulePrefix, rule.Window, first))
		} else {
			windows[window] = i
		}
	}
	if (single || len(p.Rules) > 0 || p.Mode != "") &&
		p.Mode != v1.LowUtilizationAverage && p.Mode != v1.LowUtilizationMin {
		errs = append(errs, fmt.Errorf("%s: invalid mode %q, supported: [%s, %s]",
			prefix, p.Mode, v1.LowUtilizationAverage, v1.LowUtilizationMin))
	}
	for _, field := range []struct{ name, value string }{
		{"gracePeriod", p.GracePeriod}, {"notifyBefore", p.NotifyBefore}, {"cooldown", p.Cooldown},
	} {
		if field.value == "" {
			continue
		}
		if d, err := time.ParseDuration(field.value); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid %s %q: %v", prefix, field.name, field.value, err))
		} else if d < 0 {
			errs = append(errs, fmt.Errorf("%s: %s must not be negative, got %s", prefix, field.name, field.value))
		}
	}
	return errs
}

// validateLowUtilizationRule returns the rule's window, 0 when it is invalid, and the rule's errors.
func validateLowUtilizationRule(prefix string, rule v1.LowUtilizationRule) (time.Duration, []error) {
	var errs []error
	if rule.Threshold < 0 || rule.Threshold > 100 {
		errs = append(errs, fmt.Errorf("%s: threshold must be between 0 and 100, got %d", prefix, rule.Threshold))
	}
	window, err := time.ParseDuration(rule.Window)
	if err != nil {
		return 0, append(errs, fmt.Errorf("%s: invalid window %q: %v", prefix, rule.Window, err))
	}
	if window < 5*time.Minute || window > 24*time.Hour {
		return 0, append(errs, fmt.Errorf("%s: window must be between 5m and 24h, got %s", prefix, rule.Window))
	}
	return window, errs
}

// WholeMinuteWarnings warns of the windows of p that are not whole minutes, which a data plane,
// reading utilization at a 1-minute step, does not compute. They are warnings, not errors: the
// migration creates policies from workspaces' values and the policies are written back to other
// workspaces, and an object holding such a window must stay writable.
func WholeMinuteWarnings(prefix string, p *v1.LowUtilizationPolicy) []string {
	var out []string
	for _, w := range lowUtilizationWindows(p) {
		if w%time.Minute != 0 {
			out = append(out, fmt.Sprintf("%s: window %s is not whole minutes; a cluster that computes utilization "+
				"from its GPUUtilization objects does not compute it, so the rule stays undecided there", prefix, w))
		}
	}
	return out
}

// lowUtilizationWindows is the windows of p that parse, the legacy one first.
func lowUtilizationWindows(p *v1.LowUtilizationPolicy) []time.Duration {
	if p == nil {
		return nil
	}
	var out []time.Duration
	for _, s := range append([]string{p.Window}, ruleWindows(p.Rules)...) {
		if d, err := time.ParseDuration(s); err == nil {
			out = append(out, d)
		}
	}
	return out
}

func ruleWindows(rules []v1.LowUtilizationRule) []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = r.Window
	}
	return out
}

// validateCap checks a resource ceiling: each field is a positive quantity, a whole number of
// GPUs, or "-1" when noLimit allows it.
func validateCap(prefix string, c *v1.ResourceCap, noLimit bool) []error {
	if c == nil || *c == (v1.ResourceCap{}) {
		return []error{fmt.Errorf("%s: empty, remove it to inherit", prefix)}
	}
	var errs []error
	for _, field := range []struct{ name, value string }{{"cpu", c.CPU}, {"memory", c.Memory}, {"gpu", c.GPU}} {
		if field.value == "" {
			continue
		}
		path := prefix + "." + field.name
		if field.value == v1.NoLimitStr {
			if !noLimit {
				errs = append(errs, fmt.Errorf("%s: -1 is not allowed here", path))
			}
			continue
		}
		q, err := resource.ParseQuantity(field.value)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: invalid quantity %q: %v", path, field.value, err))
		case q.Sign() <= 0:
			errs = append(errs, fmt.Errorf("%s: must be positive, got %s", path, field.value))
		case field.name == "gpu" && q.MilliValue()%1000 != 0:
			errs = append(errs, fmt.Errorf("%s: must be a whole number, got %s", path, field.value))
		}
	}
	return errs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

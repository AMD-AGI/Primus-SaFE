/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func errorText(errs []error) string {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "\n")
}

func TestValidatePolicyAcceptsPhaseA(t *testing.T) {
	for _, p := range []*v1.Policy{
		testPolicy("a", nil, v1.PolicyRules{LowUtilization: testLowUtil(10)}),
		testPolicy("b", []string{common.SandboxKind}, v1.PolicyRules{
			LowUtilization: &v1.LowUtilizationPolicy{Disabled: true}, IdleTime: v1.NoLimitStr}),
		testPolicy("c", nil, v1.PolicyRules{IdleTime: "12h"}),
		testPolicy("d", []string{common.SandboxKind, common.PytorchJobKind}, v1.PolicyRules{IdleTime: "1m"}),
	} {
		assert.Empty(t, ValidatePolicy(p, ValidateOptions{}), p.Name)
	}
}

func TestValidateMaxRuntimeSwitch(t *testing.T) {
	pt := runtimePolicy("pt-3d", []string{common.PytorchJobKind}, 259200)
	inf := runtimePolicy("inf", nil, v1.NoLimit)
	opts := ValidateOptions{MaxRuntime: true}
	assert.Empty(t, ValidatePolicy(pt, opts))
	assert.Empty(t, ValidatePolicy(inf, opts))

	lookup := func(name string) *v1.Policy {
		return map[string]*v1.Policy{"pt-3d": pt, "inf": inf}[name]
	}
	// Runtime policies may be bound at default in both sets, in a workspace or a cluster config.
	cfg := testConfig(v1.PolicyTargetCluster, "c1", &v1.PolicyBindings{Default: []string{"pt-3d"}},
		&v1.PolicyBindings{Default: []string{"inf"}})
	assert.Empty(t, ValidateConfig(cfg, lookup, opts))
	// Users stay for phase b.
	cfg = testConfig(v1.PolicyTargetWorkspace, "ws", nil, &v1.PolicyBindings{Users: map[string][]string{"u1": {"inf"}}})
	assert.Contains(t, errorText(ValidateConfig(cfg, lookup, opts)), "spec.oneOf.users: not supported yet")
}

func TestValidatePolicyRejects(t *testing.T) {
	maxRuntime := map[string]int{string(v1.TrainScope): 30}
	cases := []struct {
		name   string
		policy *v1.Policy
		opts   ValidateOptions
		want   string
	}{
		{"no rule", testPolicy("p", nil, v1.PolicyRules{}), ValidateOptions{}, "spec.rules: set at least one rule"},
		{"unknown kind", testPolicy("p", []string{"Nope"}, v1.PolicyRules{IdleTime: "1h"}), ValidateOptions{},
			`spec.workloadKinds[0]: unknown workload kind "Nope"`},
		{"repeated kind", testPolicy("p", []string{common.SandboxKind, common.SandboxKind}, v1.PolicyRules{IdleTime: "1h"}),
			ValidateOptions{}, "spec.workloadKinds[1]: Sandbox is repeated"},
		{"idle time on other kinds", testPolicy("p", []string{common.DeploymentKind}, v1.PolicyRules{IdleTime: "1h"}),
			ValidateOptions{}, "spec.rules.idleTime: applies only to [Sandbox, PyTorchJob]"},
		{"short idle time", testPolicy("p", nil, v1.PolicyRules{IdleTime: "30s"}), ValidateOptions{},
			"spec.rules.idleTime: must be at least 1m0s"},
		{"bad idle time", testPolicy("p", nil, v1.PolicyRules{IdleTime: "soon"}), ValidateOptions{},
			`spec.rules.idleTime: invalid duration "soon"`},
		{"legacy single rule", testPolicy("p", nil, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Threshold: 5, Window: "1h", Mode: v1.LowUtilizationAverage}}), ValidateOptions{},
			"threshold and window are not allowed, use rules"},
		{"disabled with fields", testPolicy("p", nil, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Disabled: true, DryRun: true}}), ValidateOptions{}, "disabled must be the only field"},
		{"short window", testPolicy("p", nil, v1.PolicyRules{LowUtilization: &v1.LowUtilizationPolicy{
			Mode: v1.LowUtilizationAverage, Rules: []v1.LowUtilizationRule{{Threshold: 5, Window: "1m"}}}}),
			ValidateOptions{}, "window must be between 5m and 24h"},
		{"runtime switched off", testPolicy("p", nil, v1.PolicyRules{MaxRuntime: maxRuntime}), ValidateOptions{},
			"spec.rules.maxRuntime: not supported yet"},
		{"runtime range", testPolicy("p", nil, v1.PolicyRules{MaxRuntime: maxRuntime}), ValidateOptions{MaxRuntime: true},
			"spec.rules.maxRuntime[Train]: must be between 60 and 2592000"},
		{"runtime unknown scope", testPolicy("p", nil, v1.PolicyRules{MaxRuntime: map[string]int{"Batch": 3600}}),
			ValidateOptions{MaxRuntime: true}, `spec.rules.maxRuntime[Batch]: unknown workload scope "Batch"`},
		{"runtime scope outside kinds", testPolicy("p", []string{common.PytorchJobKind},
			v1.PolicyRules{MaxRuntime: map[string]int{string(v1.CICDScope): 3600}}), ValidateOptions{MaxRuntime: true},
			"spec.rules.maxRuntime[CICD]: none of the kinds of CICD is in workloadKinds"},
		{"resources with the runtime switch", testPolicy("p", nil, v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}}),
			ValidateOptions{MaxRuntime: true}, "spec.rules.maxResources: not supported yet"},
		{"resources by kind", testPolicy("p", []string{common.PytorchJobKind},
			v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}}), ValidateOptions{PhaseB: true},
			"spec.rules.maxResources: applies to every workload kind, remove workloadKinds"},
		{"team total no limit", testPolicy("p", nil, v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "-1"}}),
			ValidateOptions{PhaseB: true}, "spec.rules.teamMaxResources.gpu: -1 is not allowed here"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Contains(t, errorText(ValidatePolicy(c.policy, c.opts)), c.want)
		})
	}
}

func ptrInt(v int) *int {
	return &v
}

func TestWholeMinuteWarnings(t *testing.T) {
	part := &v1.LowUtilizationPolicy{Window: "330s", Rules: []v1.LowUtilizationRule{{Threshold: 5, Window: "5m30s"}, {Threshold: 5, Window: "1h"}}}
	warnings := WholeMinuteWarnings("p", part)
	if assert.Len(t, warnings, 2) {
		assert.Contains(t, warnings[0], "p: window 5m30s is not whole minutes")
	}
	assert.Empty(t, WholeMinuteWarnings("p", nil))
	assert.Empty(t, WholeMinuteWarnings("p", &v1.LowUtilizationPolicy{Window: "soon"}), "an unparseable window is reported elsewhere")
	assert.Empty(t, ValidateLowUtilization("p", &v1.LowUtilizationPolicy{Mode: v1.LowUtilizationAverage,
		Rules: []v1.LowUtilizationRule{{Threshold: 5, Window: "5m30s"}}}, false), "a part-minute window is not an error")
}

func TestValidateConfig(t *testing.T) {
	policies := map[string]*v1.Policy{
		"lt":    testPolicy("lt", nil, v1.PolicyRules{LowUtilization: testLowUtil(10)}),
		"idle":  testPolicy("idle", nil, v1.PolicyRules{IdleTime: "1h"}),
		"team":  testPolicy("team", nil, v1.PolicyRules{TeamMaxResources: &v1.ResourceCap{GPU: "64"}}),
		"nodes": testPolicy("nodes", nil, v1.PolicyRules{WorkloadMaxNodes: ptrInt(4)}),
	}
	lookup := func(name string) *v1.Policy { return policies[name] }
	ok := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"lt", "idle"}}, &v1.PolicyBindings{Default: []string{"idle"}})
	assert.Empty(t, ValidateConfig(ok, lookup, ValidateOptions{}))

	phaseB := ValidateOptions{PhaseB: true}
	cases := []struct {
		name   string
		config *v1.PolicyConfig
		opts   ValidateOptions
		want   string
	}{
		{"name does not match target", func() *v1.PolicyConfig {
			c := testConfig(v1.PolicyTargetWorkspace, "ws", nil, nil)
			c.Name = "ws"
			return c
		}(), ValidateOptions{}, `metadata.name: must be "workspace-ws"`},
		{"missing policy", testConfig(v1.PolicyTargetCluster, "c1",
			&v1.PolicyBindings{Default: []string{"nope"}}, nil), ValidateOptions{},
			"spec.allOf.default[0]: Policy nope does not exist"},
		{"repeated policy", testConfig(v1.PolicyTargetCluster, "c1",
			&v1.PolicyBindings{Default: []string{"lt", "lt"}}, nil), ValidateOptions{},
			"spec.allOf.default[1]: lt is repeated"},
		{"users before phase b", testConfig(v1.PolicyTargetWorkspace, "ws",
			nil, &v1.PolicyBindings{Users: map[string][]string{"u1": {"idle"}}}), ValidateOptions{},
			"spec.oneOf.users: not supported yet"},
		{"users on a cluster", testConfig(v1.PolicyTargetCluster, "c1",
			&v1.PolicyBindings{Users: map[string][]string{"u1": {"idle"}}}, nil), phaseB,
			"spec.allOf.users: not allowed in a cluster config"},
		{"node ceiling per user", testConfig(v1.PolicyTargetWorkspace, "ws",
			&v1.PolicyBindings{Users: map[string][]string{"u1": {"nodes"}}}, nil), phaseB,
			"spec.allOf.users[u1][0]: Policy nodes sets workloadMaxNodes, which may not be bound at user in allOf"},
		{"team total in default", testConfig(v1.PolicyTargetWorkspace, "ws",
			&v1.PolicyBindings{Default: []string{"team"}}, nil), phaseB,
			"Policy team sets teamMaxResources, which may not be bound at default in allOf"},
		{"team total in oneOf", testConfig(v1.PolicyTargetWorkspace, "ws",
			nil, &v1.PolicyBindings{Teams: map[string][]string{"t1": {"team"}}}), phaseB,
			"may not be bound at team in oneOf"},
		{"empty entry", testConfig(v1.PolicyTargetWorkspace, "ws",
			&v1.PolicyBindings{Teams: map[string][]string{"t1": {}}}, nil), phaseB,
			"spec.allOf.teams[t1]: empty, remove it"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Contains(t, errorText(ValidateConfig(c.config, lookup, c.opts)), c.want)
		})
	}
	team := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Teams: map[string][]string{"t1": {"team"}}}, nil)
	assert.Empty(t, ValidateConfig(team, lookup, phaseB))
	perPerson := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Teams: map[string][]string{"t1": {"lt", "idle"}}, Users: map[string][]string{"u1": {"lt"}}},
		&v1.PolicyBindings{Users: map[string][]string{"u2": {"lt", "idle"}}})
	assert.Empty(t, ValidateConfig(perPerson, lookup, phaseB))
}

func TestValidateConfigSize(t *testing.T) {
	users := map[string][]string{}
	for i := 0; i < 6000; i++ {
		users[fmt.Sprintf("user-%05d-%s", i, strings.Repeat("x", 80))] = []string{"idle"}
	}
	c := testConfig(v1.PolicyTargetWorkspace, "ws", nil, &v1.PolicyBindings{Users: users})
	lookup := func(string) *v1.Policy { return testPolicy("idle", nil, v1.PolicyRules{IdleTime: "1h"}) }
	assert.Contains(t, errorText(ValidateConfig(c, lookup, ValidateOptions{PhaseB: true})), "at most 524288")
}

func TestPlacements(t *testing.T) {
	c := testConfig(v1.PolicyTargetWorkspace, "ws",
		&v1.PolicyBindings{Default: []string{"p"}, Teams: map[string][]string{"t1": {"p"}}},
		&v1.PolicyBindings{Users: map[string][]string{"u1": {"p"}, "u2": {"q"}}})
	got := []string{}
	for _, b := range Placements(c, "p") {
		got = append(got, string(b.Set)+"."+b.LevelName())
	}
	assert.Equal(t, []string{"allOf.default", "allOf.team:t1", "oneOf.user"}, got)
	assert.True(t, c.References("q"))
	assert.False(t, c.References("r"))
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

func nodesPolicy(name string, kinds []string, nodes int) *v1.Policy {
	return testPolicy(name, kinds, v1.PolicyRules{WorkloadMaxNodes: &nodes})
}

func TestWorkloadMaxNodesTakesTheSmallestInAllOf(t *testing.T) {
	four, eight := nodesPolicy("four", nil, 4), nodesPolicy("eight", nil, 8)
	pt := nodesPolicy("pt-two", []string{common.PytorchJobKind}, 2)
	idle := testPolicy("idle", nil, v1.PolicyRules{IdleTime: "1h"})
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Default: []string{"eight", "four", "pt-two", "idle"}}, nil)
	e := testIndex([]v1.Workspace{*testWorkspace("ws", "c1")}, []*v1.PolicyConfig{cfg}, four, eight, pt, idle).For("ws")

	nodes, b := e.WorkloadMaxNodes("u1", nil, common.DeploymentKind)
	assert.Equal(t, 4, nodes)
	assert.Equal(t, "four", b.Name())
	nodes, b = e.WorkloadMaxNodes("u1", nil, common.PytorchJobKind)
	assert.Equal(t, 2, nodes)
	assert.Equal(t, "pt-two", b.Name())

	none := testIndex([]v1.Workspace{*testWorkspace("ws", "c1")}, nil).For("ws")
	nodes, b = none.WorkloadMaxNodes("u1", nil, common.PytorchJobKind)
	assert.Equal(t, 0, nodes)
	assert.Nil(t, b)
}

func TestValidateWorkloadMaxNodes(t *testing.T) {
	assert.Empty(t, ValidatePolicy(nodesPolicy("p", nil, 4), ValidateOptions{}))
	assert.Empty(t, ValidatePolicy(nodesPolicy("p", []string{common.PytorchJobKind}, 1), ValidateOptions{}))
	for _, bad := range []int{0, -1, MaxWorkloadMaxNodes + 1} {
		assert.Contains(t, errorText(ValidatePolicy(nodesPolicy("p", nil, bad), ValidateOptions{})),
			"spec.rules.workloadMaxNodes: must be between 1 and", bad)
	}

	p := nodesPolicy("four", nil, 4)
	lookup := func(name string) *v1.Policy { return map[string]*v1.Policy{"four": p}[name] }
	for _, target := range []v1.PolicyTargetKind{v1.PolicyTargetWorkspace, v1.PolicyTargetCluster} {
		cfg := testConfig(target, "x", &v1.PolicyBindings{Default: []string{"four"}}, nil)
		assert.Empty(t, ValidateConfig(cfg, lookup, ValidateOptions{}), target)
	}
	cfg := testConfig(v1.PolicyTargetWorkspace, "ws", nil, &v1.PolicyBindings{Default: []string{"four"}})
	assert.Contains(t, errorText(ValidateConfig(cfg, lookup, ValidateOptions{})),
		"Policy four sets workloadMaxNodes, which may not be bound at default in oneOf")
	cfg = testConfig(v1.PolicyTargetWorkspace, "ws", &v1.PolicyBindings{Users: map[string][]string{"u1": {"four"}}}, nil)
	assert.Contains(t, errorText(ValidateConfig(cfg, lookup, ValidateOptions{PhaseB: true})),
		"Policy four sets workloadMaxNodes, which may not be bound at user in allOf")
}

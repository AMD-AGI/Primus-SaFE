/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestPolicyName(t *testing.T) {
	assert.Equal(t, "ws-alice", PolicyName("ws", "alice"))
	assert.Equal(t, "ws-alice", PersonalPolicyName("ws", "alice"))
	dotted := PolicyName("ws", "a.b")
	assert.True(t, strings.HasPrefix(dotted, "ws-a-b-"), dotted)
	assert.NotEqual(t, dotted, PolicyName("ws", "a-b"))
	long := PolicyName("ws", strings.Repeat("x", 80))
	assert.Len(t, long, 63)
	assert.NotEqual(t, long, PolicyName("ws", strings.Repeat("x", 81)))
}

func TestNewInheritingConfig(t *testing.T) {
	ws := testWorkspace("ws", "c1")
	ws.UID = "uid-ws"
	c := NewInheritingConfig(ws, nil)
	assert.Equal(t, "workspace-ws", c.Name)
	assert.Nil(t, c.Spec.AllOf)
	assert.Equal(t, "c1", v1.GetLabel(c, v1.ClusterIdLabel))
	if assert.Len(t, c.OwnerReferences, 1) {
		assert.Equal(t, ws.UID, c.OwnerReferences[0].UID)
	}

	cluster := testConfig(v1.PolicyTargetCluster, "c1", &v1.PolicyBindings{Default: []string{"a", "b"}},
		&v1.PolicyBindings{Default: []string{"o"}, Users: map[string][]string{"u": {"x"}}})
	c = NewInheritingConfig(ws, cluster)
	assert.Equal(t, []string{"a", "b"}, c.Spec.AllOf.Default)
	assert.Equal(t, &v1.PolicyBindings{Default: []string{"o"}}, c.Spec.OneOf)
	assert.False(t, AttachDefault(c, "a"))
	assert.True(t, AttachDefault(c, "c"))
	assert.Equal(t, []string{"a", "b", "c"}, c.Spec.AllOf.Default)
	cluster.Spec.AllOf.Default[0] = "changed"
	assert.Equal(t, "a", c.Spec.AllOf.Default[0])
}

func TestNewPersonalPolicy(t *testing.T) {
	rules := v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "8"}}
	p := NewPersonalPolicy("ws", "alice", rules)
	assert.Equal(t, "ws-alice", p.Name)
	assert.Equal(t, rules, p.Spec.Rules)
	assert.Equal(t, "ws", v1.GetLabel(p, v1.PolicyWorkspaceLabel))
	assert.Equal(t, "alice", v1.GetLabel(p, v1.PolicyUserLabel))
}

func TestNewWorkspaceConfig(t *testing.T) {
	ws := testWorkspace("ws", "c1")
	c := NewWorkspaceConfig(ws, []string{"a", "b", "a"})
	assert.Equal(t, "workspace-ws", c.Name)
	assert.Equal(t, v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws"}, c.Spec.Target)
	assert.Equal(t, []string{"a", "b"}, c.Spec.AllOf.Default)
	assert.Nil(t, c.Spec.OneOf)
	assert.Equal(t, "ws", v1.GetLabel(c, v1.WorkspaceIdLabel))
	assert.Equal(t, "c1", v1.GetLabel(c, v1.ClusterIdLabel))
	assert.Empty(t, c.OwnerReferences, "a workspace without a UID is not stored yet")

	assert.False(t, AttachDefault(NewWorkspaceConfig(ws, nil)))
	assert.Nil(t, NewWorkspaceConfig(ws, nil).Spec.AllOf)
}

func TestSetOwner(t *testing.T) {
	ws := testWorkspace("ws", "c1")
	ws.UID = "uid-ws"
	c := NewWorkspaceConfig(ws, nil)
	SetOwner(c, ws, v1.WorkspaceKind)
	if assert.Len(t, c.OwnerReferences, 1) {
		ref := c.OwnerReferences[0]
		assert.Equal(t, v1.SchemeGroupVersion.String(), ref.APIVersion)
		assert.Equal(t, v1.WorkspaceKind, ref.Kind)
		assert.Equal(t, "ws", ref.Name)
		assert.Equal(t, ws.UID, ref.UID)
	}

	other := testWorkspace("other", "c1")
	other.UID = "uid-other"
	SetOwner(c, other, v1.WorkspaceKind)
	assert.Len(t, c.OwnerReferences, 2)
}

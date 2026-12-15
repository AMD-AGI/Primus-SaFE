/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policytest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
)

func load(t *testing.T, objs []client.Object, workspace string) *policy.Effective {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	e, err := policy.Load(context.Background(), c, workspace)
	require.NoError(t, err)
	return e
}

func count[T client.Object](objs []client.Object) int {
	n := 0
	for _, o := range objs {
		if _, ok := o.(T); ok {
			n++
		}
	}
	return n
}

// The policies WithQuota builds give each user the ceiling the quota describes.
func TestWithQuota(t *testing.T) {
	train := string(v1.TrainScope)
	existing := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws"}, Spec: v1.WorkspaceSpec{Cluster: "c1"}}
	objs := WithQuota([]client.Object{existing}, Quota{
		Workspace:    "ws",
		MaxResources: &v1.ResourceCap{CPU: "16", GPU: "8"},
		MaxRuntime:   map[string]int{train: 3600},
		Users: map[string]Own{
			"alice": {MaxResources: &v1.ResourceCap{GPU: "16"}, MaxRuntime: map[string]int{train: 7200}},
			"bob":   {},
		},
		Teams: map[string]v1.ResourceCap{"t1": {GPU: "32"}},
	})
	assert.Equal(t, 1, count[*v1.Workspace](objs), "the workspace among the objects is reused")
	assert.Equal(t, 1, count[*v1.PolicyConfig](objs))
	// The default tier, the tiers of alice and bob, alice's personal policy and the team total.
	assert.Equal(t, 5, count[*v1.Policy](objs))

	e := load(t, objs, "ws")
	limits, teams := e.Quota("carol", []string{"t1"}, train)
	assert.Equal(t, quota.Limits{CPU: "16", GPU: "8", RuntimeSeconds: 3600}, limits)
	assert.Equal(t, []quota.TeamLimit{{Team: "t1", GPU: "32"}}, teams)

	limits, teams = e.Quota("alice", []string{"t1"}, train)
	assert.Equal(t, quota.Limits{CPU: "16", GPU: "16", RuntimeSeconds: 7200}, limits)
	assert.Empty(t, teams, "alice's own GPU ceiling leaves her out of the team total")

	limits, _ = e.Quota("bob", nil, train)
	assert.Equal(t, quota.Limits{CPU: "16", GPU: "8", RuntimeSeconds: 3600}, limits)
}

// A quota without a default ceiling binds only the users with an own one, and its workspace is
// added when the objects lack it.
func TestWithQuotaWithoutDefault(t *testing.T) {
	objs := WithQuota(nil, Quota{
		Workspace: "solo",
		Users: map[string]Own{
			"dave": {MaxResources: &v1.ResourceCap{GPU: "4"}},
			"erin": {},
		},
	})
	assert.Equal(t, 1, count[*v1.Workspace](objs))
	assert.Equal(t, 1, count[*v1.Policy](objs), "only dave has a ceiling, and no team total needs a personal policy")

	e := load(t, objs, "solo")
	limits, _ := e.Quota("dave", nil, string(v1.TrainScope))
	assert.Equal(t, quota.Limits{GPU: "4"}, limits)
	limits, _ = e.Quota("erin", nil, string(v1.TrainScope))
	assert.Equal(t, quota.Limits{}, limits)
}

func TestCeiling(t *testing.T) {
	objs := Ceiling("ws", v1.PolicyRules{MaxResources: &v1.ResourceCap{GPU: "2"}})
	require.Len(t, objs, 3)
	limits, _ := load(t, objs, "ws").Quota("anyone", nil, string(v1.TrainScope))
	assert.Equal(t, quota.Limits{GPU: "2"}, limits)
}

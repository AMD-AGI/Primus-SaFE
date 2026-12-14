/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

func putTier(t *testing.T, f *accessFixture, name string, body view.PutPolicyRequest) (view.PolicyResponse, int, string) {
	t.Helper()
	rsp := qosCall(t, f.h, userAdmin, name, http.MethodPut, body, f.h.PutPolicy)
	var got view.PolicyResponse
	if rsp.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &got))
	}
	return got, rsp.Code, rsp.Body.String()
}

// tierLabels returns the labels of a tier with more labels added.
func tierLabels(more map[string]string) map[string]string {
	out := map[string]string{v1.PolicyTierLabel: v1.TrueStr}
	for k, v := range more {
		out[k] = v
	}
	return out
}

// PUT /policies writes the tier label and the display labels sent, and refuses owner labels a caller
// made up and personal policies.
func TestPutPolicySyncsLabels(t *testing.T) {
	f := newAccessFixture(t)
	body := view.PutPolicyRequest{
		Rules:       v1.PolicyRules{IdleTime: "2h"},
		Labels:      tierLabels(map[string]string{v1.PolicyTierOrderLabel: "10", v1.PolicyTierClusterLabel: "c1"}),
		Annotations: map[string]string{v1.PolicyDisplayNameAnnotation: "Basic · 1 node"},
	}
	got, code, msg := putTier(t, f, "basic", body)
	require.Equal(t, http.StatusOK, code, msg)
	assert.Equal(t, map[string]string{
		v1.PolicyTierLabel:        v1.TrueStr,
		v1.PolicyTierOrderLabel:   "10",
		v1.PolicyTierClusterLabel: "c1",
	}, got.Labels)
	assert.Equal(t, "Basic · 1 node", got.Annotations[v1.PolicyDisplayNameAnnotation])

	// Without labels the labels stay; labels without the tier label make it a plain policy, which
	// drops the tier order and cluster.
	body = view.PutPolicyRequest{ResourceVersion: got.ResourceVersion, Rules: v1.PolicyRules{IdleTime: "3h"}}
	got, code, msg = putTier(t, f, "basic", body)
	require.Equal(t, http.StatusOK, code, msg)
	assert.Equal(t, v1.TrueStr, got.Labels[v1.PolicyTierLabel])
	assert.Equal(t, "10", got.Labels[v1.PolicyTierOrderLabel])
	body = view.PutPolicyRequest{ResourceVersion: got.ResourceVersion, Rules: v1.PolicyRules{IdleTime: "3h"},
		Labels: map[string]string{}}
	got, code, msg = putTier(t, f, "basic", body)
	require.Equal(t, http.StatusOK, code, msg)
	assert.Nil(t, got.Labels)

	for name, bad := range map[string]view.PutPolicyRequest{
		"tier label not true": {Rules: v1.PolicyRules{IdleTime: "1h"}, Labels: map[string]string{v1.PolicyTierLabel: "yes"}},
		"owner label":         {Rules: v1.PolicyRules{IdleTime: "1h"}, Labels: map[string]string{v1.PolicyUserLabel: "alice"}},
		"unknown label":       {Rules: v1.PolicyRules{IdleTime: "1h"}, Labels: map[string]string{"team": "x"}},
		"order not a tier":    {Rules: v1.PolicyRules{IdleTime: "1h"}, Labels: map[string]string{v1.PolicyTierOrderLabel: "1"}},
		"bad order":           {Rules: v1.PolicyRules{IdleTime: "1h"}, Labels: tierLabels(map[string]string{v1.PolicyTierOrderLabel: "first"})},
		"team counted":        {Rules: v1.PolicyRules{IdleTime: "1h"}, Annotations: map[string]string{v1.PolicyTeamCountedAnnotation: v1.TrueStr}},
		"unknown annotation":  {Rules: v1.PolicyRules{IdleTime: "1h"}, Annotations: map[string]string{"x": "3"}},
	} {
		_, code, msg = putTier(t, f, "other", bad)
		assert.Equal(t, http.StatusBadRequest, code, name+": "+msg)
	}

	require.NoError(t, f.cli.Create(t.Context(), &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "ws1-alice",
		Labels: map[string]string{v1.PolicyWorkspaceLabel: "ws1", v1.PolicyUserLabel: "alice"}},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: "1h"}}}))
	stored := &v1.Policy{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: "ws1-alice"}, stored))
	_, code, msg = putTier(t, f, "ws1-alice", view.PutPolicyRequest{ResourceVersion: stored.ResourceVersion,
		Rules: v1.PolicyRules{IdleTime: "2h"}})
	assert.Equal(t, http.StatusBadRequest, code, "a personal policy is not edited here: "+msg)
}

func policyNames(items []view.PolicyResponse) []string {
	out := []string{}
	for _, item := range items {
		out = append(out, item.Name)
	}
	return out
}

// Updating a bound tier needs the count of its references; a stale count is a conflict. The references
// endpoint lists the places, and the list filters tiers and personal policies with their counts.
func TestTierReferences(t *testing.T) {
	f := newAccessFixture(t)
	ctx := t.Context()
	got, code, msg := putTier(t, f, "adv", view.PutPolicyRequest{Rules: v1.PolicyRules{IdleTime: "2h"},
		Labels: tierLabels(map[string]string{v1.PolicyTierOrderLabel: "20"})})
	require.Equal(t, http.StatusOK, code, msg)
	_, code, msg = putTier(t, f, "basic", view.PutPolicyRequest{Rules: v1.PolicyRules{IdleTime: "1h"},
		Labels: tierLabels(map[string]string{v1.PolicyTierOrderLabel: "10", v1.PolicyTierClusterLabel: "c2"})})
	require.Equal(t, http.StatusOK, code, msg)
	require.NoError(t, f.cli.Create(ctx, &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: "ws1-erin",
		Labels: map[string]string{v1.PolicyWorkspaceLabel: "ws1", v1.PolicyUserLabel: "erin"}},
		Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: v1.NoLimitStr}}}))
	require.NoError(t, f.cli.Create(ctx, &v1.PolicyConfig{ObjectMeta: metav1.ObjectMeta{Name: "workspace-ws1"},
		Spec: v1.PolicyConfigSpec{Target: v1.PolicyTarget{Kind: v1.PolicyTargetWorkspace, Name: "ws1"},
			AllOf: &v1.PolicyBindings{Default: []string{"adv"}, Users: map[string][]string{"alice": {"adv"}}},
			OneOf: &v1.PolicyBindings{Users: map[string][]string{"erin": {"ws1-erin"}}}}}))

	update := view.PutPolicyRequest{ResourceVersion: got.ResourceVersion, Rules: v1.PolicyRules{IdleTime: "3h"}}
	_, code, msg = putTier(t, f, "adv", update)
	assert.Equal(t, http.StatusBadRequest, code, "the count is required: "+msg)
	one := 1
	update.ExpectReferences = &one
	_, code, msg = putTier(t, f, "adv", update)
	assert.Equal(t, http.StatusConflict, code, msg)
	two := 2
	update.ExpectReferences = &two
	_, code, msg = putTier(t, f, "adv", update)
	require.Equal(t, http.StatusOK, code, msg)

	rsp := qosCall(t, f.h, userReadonly, "adv", http.MethodGet, nil, f.h.GetPolicyReferences)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	var refs view.PolicyReferencesResponse
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &refs))
	assert.Equal(t, 2, refs.Count)
	assert.Equal(t, view.PolicyReference{Config: "workspace-ws1", TargetKind: v1.PolicyTargetWorkspace,
		TargetName: "ws1", Set: "allOf", Level: "user", Key: "alice"}, refs.References[1])
	rsp = qosCall(t, f.h, userDefault, "adv", http.MethodGet, nil, f.h.GetPolicyReferences)
	assert.Equal(t, http.StatusForbidden, rsp.Code)

	list := func(user, query string) ([]view.PolicyResponse, int) {
		c := f.ctx(user, "", "")
		c.Request.URL.RawQuery = query
		res, err := f.h.listPolicy(c)
		if err != nil {
			return nil, http.StatusForbidden
		}
		return res.(*view.ListPolicyResponse).Items, http.StatusOK
	}
	items, _ := list(userAdmin, "type=tier")
	require.Len(t, items, 2)
	assert.Equal(t, "basic", items[0].Name, "tiers sort by their order")
	assert.Equal(t, 2, *items[1].References)
	items, _ = list(userAdmin, "type=tier&cluster=c1")
	require.Len(t, items, 1)
	assert.Equal(t, "adv", items[0].Name)
	items, _ = list(userAdmin, "type=personal")
	assert.Equal(t, []string{"ws1-erin"}, policyNames(items))

	_, code = list(userDefault, "type=tier")
	assert.Equal(t, http.StatusForbidden, code, "a member manages no workspace")
	require.NoError(t, f.cli.Create(ctx, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec: v1.WorkspaceSpec{Cluster: "c1"}}))
	for name, cluster := range map[string]string{"c1-idle1h": "c1", "c2-idle1h": "c2"} {
		require.NoError(t, f.cli.Create(ctx, &v1.Policy{ObjectMeta: metav1.ObjectMeta{Name: name,
			Labels: tierLabels(map[string]string{v1.PolicyTierClusterLabel: cluster})},
			Spec: v1.PolicySpec{Rules: v1.PolicyRules{IdleTime: "1h"}}}))
	}
	u := &v1.User{}
	require.NoError(t, f.cli.Get(ctx, client.ObjectKey{Name: userDefault}, u))
	commonuser.AssignWorkspace(u, "ws1")
	commonuser.AssignManagedWorkspace(u, "ws1")
	require.NoError(t, f.cli.Update(ctx, u))
	items, code = list(userDefault, "type=tier")
	require.Equal(t, http.StatusOK, code, "a manager lists the tiers to choose from")
	assert.Equal(t, []string{"adv", "c1-idle1h"}, policyNames(items), "not the tiers of other clusters")
	_, code = list(userDefault, "type=personal")
	assert.Equal(t, http.StatusForbidden, code, "a manager lists only the tiers")
	_, code = list(userDefault, "")
	assert.Equal(t, http.StatusForbidden, code)
}

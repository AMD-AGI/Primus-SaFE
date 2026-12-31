/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestClaimedIds(t *testing.T) {
	condition := func(name string, clusters []string, c v1.NodeConditionSource) v1.FaultRule {
		return v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.FaultRuleSpec{Disabled: true,
			Clusters: v1.SuiteClusterSelector{Names: clusters}, Sources: []v1.FaultSource{{Name: "a", NodeCondition: &c}}}}
	}
	rules := []v1.FaultRule{
		condition("not-ready", []string{"c1", "c2"}, v1.NodeConditionSource{Type: "Ready"}),
		condition("disk", []string{"c1"}, v1.NodeConditionSource{Type: "DiskPressure"}),
		condition("link", []string{"c1"}, v1.NodeConditionSource{Check: "009"}),
		condition("lost", []string{"c1"}, v1.NodeConditionSource{Type: v1.NodeConditionGPUMissing}),
	}
	cluster := func(name string) *v1.Cluster { return &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}} }
	assert.Equal(t, map[string]bool{"notready": true, "diskpressure": true, "009": true}, ClaimedIds(rules, cluster("c1")))
	assert.Equal(t, map[string]bool{"notready": true}, ClaimedIds(rules, cluster("c2")))
	assert.Empty(t, ClaimedIds(rules, cluster("c3")))
}

func TestDetail(t *testing.T) {
	at := metav1.NewTime(time.Date(2027, 1, 8, 8, 0, 0, 0, time.UTC))
	f := &v1.Fault{Spec: v1.FaultSpec{Source: v1.FaultSourceRule, CheckIds: []string{"009"}, NotIsolatedReason: v1.FaultStopped, StoppedBy: "admin", StoppedAt: &at},
		Status: v1.FaultStatus{Signals: []v1.FaultSignal{{Source: "a", Kind: v1.FaultSignalMetric, Active: true, StartsAt: at}}, EndReason: v1.FaultEndStopped}}
	d := DecodeDetail(EncodeDetail(f))
	assert.Equal(t, []string{"009"}, d.CheckIds)
	assert.Equal(t, "admin", d.StoppedBy)
	assert.Equal(t, v1.FaultEndStopped, d.EndReason)
	assert.True(t, d.Signals[0].StartsAt.Equal(&at))
	assert.Empty(t, EncodeDetail(&v1.Fault{Spec: v1.FaultSpec{MonitorId: "001"}}))
	assert.Equal(t, Detail{}, DecodeDetail(""))
	assert.Equal(t, Detail{}, DecodeDetail(`{"signals": "x"`))
}

func TestMatchesWorkload(t *testing.T) {
	assert.True(t, MatchesWorkload(nil, "Deployment"))
	assert.True(t, MatchesWorkload(&v1.RuleWorkloads{}, "Deployment"))
	w := &v1.RuleWorkloads{Scopes: []v1.WorkspaceScope{v1.TrainScope}, Kinds: []string{"Authoring"}}
	for kind, want := range map[string]bool{"PyTorchJob": true, "Job": true, "Authoring": true, "RayJob": false, "Deployment": false, "": false} {
		assert.Equal(t, want, MatchesWorkload(w, kind), kind)
	}
}

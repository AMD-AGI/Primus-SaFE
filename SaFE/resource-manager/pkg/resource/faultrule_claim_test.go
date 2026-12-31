/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// nodeRules are a rule on Ready and one on check 009, for cluster c1 only.
func nodeRules() []client.Object {
	rule := func(name string, c v1.NodeConditionSource) *v1.FaultRule {
		return &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.FaultRuleSpec{Clusters: v1.SuiteClusterSelector{Names: []string{"c1"}},
			Sources: []v1.FaultSource{{Name: "a", NodeCondition: &c}}}}
	}
	return []client.Object{rule("node-not-ready", v1.NodeConditionSource{Type: "Ready", Status: []string{"False"}}),
		rule("gpu-link-error", v1.NodeConditionSource{Check: "009"}),
		&v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2"}}}
}

// The conditions the FaultRules judge on a cluster make and end no fault from the ConfigMap; the others, and those of a
// cluster without the rules, do as before.
func TestProcessFaultLeavesTheConditionsOfFaultRulesAlone(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: common.PrimusFault, Namespace: common.PrimusSafeNamespace}, Data: map[string]string{
		"a": `{"id":"NotReady","action":"taint","toggle":"on"}`, "b": `{"id":"009","action":"taint","toggle":"on"}`, "c": `{"id":"002","action":"taint","toggle":"on"}`}}
	conditions := func(ready, checks corev1.ConditionStatus) []corev1.NodeCondition {
		return []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}, {Type: v1.PrimusSafePrefix + "009", Status: checks}, {Type: v1.PrimusSafePrefix + "002", Status: checks}}
	}
	for cluster, want := range map[string][]string{"c1": {"n1-002"}, "c2": {"n1-002", "n1-009", "n1-notready"}} {
		node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1.NodeSpec{Cluster: ptr.To(cluster)}}
		r := newNodeK8sReconciler(t, append(nodeRules(), node, cm)...)
		names := func() []string {
			faults, err := listFaults(context.Background(), r.Client, nil)
			require.NoError(t, err)
			var out []string
			for _, f := range faults {
				out = append(out, f.Name)
			}
			return out
		}
		bad, good := conditions(corev1.ConditionFalse, corev1.ConditionTrue), conditions(corev1.ConditionTrue, corev1.ConditionFalse)
		node.Status.Conditions = bad
		require.NoError(t, r.processFault(context.Background(), node, &nodeQueueMessage{adminNodeName: "n1", clusterName: cluster, oldConditions: good}))
		assert.Equal(t, want, names(), cluster)

		// The fault of a rule is the engine's to end.
		require.NoError(t, client.IgnoreAlreadyExists(r.Create(context.Background(), &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: "n1-notready"}})))
		node.Status.Conditions = good
		require.NoError(t, r.processFault(context.Background(), node, &nodeQueueMessage{adminNodeName: "n1", clusterName: cluster, oldConditions: bad}))
		assert.Equal(t, cluster == "c1", len(names()) == 1, "%s: %v", cluster, names())
	}
}

// A check a FaultRule judges stays on the node before its fault is made.
func TestClearConditionsKeepsTheChecksOfFaultRules(t *testing.T) {
	k8sNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
		{Type: v1.PrimusSafePrefix + "009", Status: corev1.ConditionTrue}, {Type: v1.PrimusSafePrefix + "002", Status: corev1.ConditionTrue}}}}
	scheme, err := genMockScheme()
	require.NoError(t, err)
	r := newMockNodeReconciler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeRules()...).Build())
	cs := k8sfake.NewClientset(k8sNode)
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1.NodeSpec{Cluster: ptr.To("c1")}}
	require.NoError(t, r.clearConditions(context.Background(), node, cs, k8sNode))
	got, err := cs.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.Status.Conditions, 1)
	assert.EqualValues(t, v1.PrimusSafePrefix+"009", got.Status.Conditions[0].Type)
}

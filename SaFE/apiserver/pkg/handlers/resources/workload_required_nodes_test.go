/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonquota "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quota"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	nodesTestCluster  = "cluster-a"
	nodesTestWorkload = "wl-pinned"
	nodesTestGone     = "node-gone"
	nodesTestHere     = "node-here"
	nodesTestMessage  = "0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector."
	nodesTestDisjoint = "It cannot start: it must run on a node that both its specified nodes and its kubernetes.io/hostname label name, " +
		"and they name no node in common.\nCreate it again with a node that both name, or without one of the two."
)

// nodesTestWorkloadOf returns a Pending workload of the test cluster that specifies the nodes, with the
// affinity annotation when affinity is not empty.
func nodesTestWorkloadOf(nodes, affinity string) *v1.Workload {
	w := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: nodesTestWorkload, Labels: map[string]string{v1.ClusterIdLabel: nodesTestCluster}},
		Spec:       v1.WorkloadSpec{Workspace: "ws-a"},
		Status:     v1.WorkloadStatus{Phase: v1.WorkloadPending},
	}
	if nodes != "" {
		w.Spec.CustomerLabels = map[string]string{common.SpecifiedNodes: nodes}
	}
	if affinity != "" {
		w.Annotations = map[string]string{v1.NodesAffinityAnnotation: affinity}
	}
	return w
}

// nodesTestHandler returns a handler whose data plane holds an unschedulable pod of the test workload and
// the objects.
func nodesTestHandler(t *testing.T, objects ...runtime.Object) *Handler {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: nodesTestWorkload + "-master-0", Namespace: "ws-a",
			Labels: map[string]string{v1.WorkloadIdLabel: nodesTestWorkload}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: nodesTestMessage}}},
	}
	data := k8sfake.NewSimpleClientset(append([]runtime.Object{pod}, objects...)...)
	manager := commonutils.NewObjectManager()
	require.NoError(t, manager.Add(nodesTestCluster,
		k8sclient.NewClientFactoryWithOnlyClient(context.Background(), nodesTestCluster, data)))
	return &Handler{clientManager: manager}
}

// TestAWorkloadPinnedToAnAbsentNodeIsToldSo checks that a Pending workload that must run on a node that is
// not in its cluster is told so in one sentence, and how it can start on the line after it.
func TestAWorkloadPinnedToAnAbsentNodeIsToldSo(t *testing.T) {
	h := nodesTestHandler(t)
	got := h.resolvePendingReason(context.Background(), nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired), "", "", false)
	reason, detail := pendingReasonParts(got)
	assert.Equal(t, "It cannot start: it must run on node "+nodesTestGone+", which is not in cluster "+nodesTestCluster+".", reason)
	assert.Equal(t, "It starts only if a node of that name joins the cluster; otherwise create it again without a "+
		"specified node, or with one that is in the cluster.", detail)
}

// TestAQueuedWorkloadPinnedToAnAbsentNodeIsToldSo checks that a workload that waits in the queue with a
// scheduler message, or behind a user quota, is told of a required node that is not in its cluster, and
// keeps the message otherwise.
func TestAQueuedWorkloadPinnedToAnAbsentNodeIsToldSo(t *testing.T) {
	const message = "In queue - insufficient resources"
	h := nodesTestHandler(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}})
	queued := func(nodes string) *v1.Workload {
		w := nodesTestWorkloadOf(nodes, common.NodesAffinityRequired)
		w.Status.QueuePosition = 2
		w.Status.Message = message
		return w
	}
	reason, _ := pendingReasonParts(h.resolvePendingReason(context.Background(), queued(nodesTestGone), "", "", false))
	assert.Equal(t, "It cannot start: it must run on node "+nodesTestGone+", which is not in cluster "+nodesTestCluster+".", reason)
	assert.Equal(t, message, h.resolvePendingReason(context.Background(), queued(nodesTestHere), "", "", false))
	assert.Equal(t, message, h.resolvePendingReason(context.Background(), queued(""), "", "", false))

	overQuota := queued(nodesTestGone)
	overQuota.Status.Message = commonquota.UserQuotaReasonPrefix + ": gpu"
	reason, _ = pendingReasonParts(h.resolvePendingReason(context.Background(), overQuota, "", "", false))
	assert.Equal(t, "It cannot start: it must run on node "+nodesTestGone+", which is not in cluster "+nodesTestCluster+".", reason)
}

// TestAWorkloadPinnedToNodesIsExplainedFromItsEvidence checks that a workload with a required node in its
// cluster gets no fixed sentence, and that the evidence names the nodes it must run on and the absent ones.
func TestAWorkloadPinnedToNodesIsExplainedFromItsEvidence(t *testing.T) {
	here := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}}
	h := nodesTestHandler(t, here)
	both := nodesTestWorkloadOf(nodesTestHere+" "+nodesTestGone, common.NodesAffinityRequired)
	assert.Empty(t, h.requiredNodesReason(context.Background(), both))
	evidence, _ := h.collectPendingEvidence(context.Background(), both)
	assert.Contains(t, evidence, "the workload must run on one of nodes "+nodesTestHere+", "+nodesTestGone+
		", as it specifies; "+nodesTestGone+" is not in cluster "+nodesTestCluster+"\n")

	preferred := nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityPreferred)
	assert.Empty(t, h.requiredNodesReason(context.Background(), preferred))
	evidence, _ = h.collectPendingEvidence(context.Background(), preferred)
	assert.NotContains(t, evidence, "must run on")

	notReady := nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired)
	notReady.Status.Phase = v1.WorkloadNotReady
	assert.Empty(t, h.requiredNodesReason(context.Background(), notReady))
}

// TestRequiredNodeNames checks that the specified nodes are required unless the affinity states otherwise or
// the workload is placed on the nodes of a claim.
func TestRequiredNodeNames(t *testing.T) {
	byHostname := nodesTestWorkloadOf("", "")
	byHostname.Spec.CustomerLabels = map[string]string{v1.K8sHostName: nodesTestHere}
	claimed := nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired)
	claimed.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "claim-1"}
	unclaimed := nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired)
	unclaimed.Status.ExternalExecution = &v1.WorkloadExternalExecution{}
	byScheduler := nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired)
	byScheduler.Status.ExternalExecution = &v1.WorkloadExternalExecution{ClaimId: "claim-1", PlacementMode: v1.ExternalPlacementKubeScheduler}
	withHostnames := func(nodes, hostnames, affinity string) *v1.Workload {
		w := nodesTestWorkloadOf(nodes, affinity)
		w.Spec.CustomerLabels[v1.K8sHostName] = hostnames
		return w
	}
	tests := []struct {
		name     string
		workload *v1.Workload
		want     []string
		others   []string
	}{
		{name: "no workload"},
		{name: "no specified node", workload: nodesTestWorkloadOf("", common.NodesAffinityRequired)},
		{name: "required", workload: nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityRequired), want: []string{nodesTestGone}},
		{name: "affinity not stated", workload: nodesTestWorkloadOf(nodesTestGone, ""), want: []string{nodesTestGone}},
		{name: "preferred", workload: nodesTestWorkloadOf(nodesTestGone, common.NodesAffinityPreferred)},
		{name: "a hostname label", workload: byHostname, want: []string{nodesTestHere}},
		{name: "placed on the nodes of a claim", workload: claimed},
		{name: "external, without a claim", workload: unclaimed, want: []string{nodesTestGone}},
		{name: "external, placed by the scheduler", workload: byScheduler, want: []string{nodesTestGone}},
		{name: "repeated and spaced names", workload: nodesTestWorkloadOf(nodesTestGone+"  "+nodesTestHere+" "+nodesTestGone, ""),
			want: []string{nodesTestGone, nodesTestHere}},
		{name: "both labels, the same node", workload: withHostnames(nodesTestHere, nodesTestHere, ""), want: []string{nodesTestHere}},
		{name: "both labels, one node in common", workload: withHostnames("node-a "+nodesTestHere, nodesTestHere+" node-b", ""),
			want: []string{nodesTestHere}, others: []string{"node-a", "node-b"}},
		{name: "both labels, no node in common", workload: withHostnames(nodesTestHere, nodesTestGone, common.NodesAffinityRequired),
			others: []string{nodesTestHere, nodesTestGone}},
		{name: "both labels, preferred", workload: withHostnames(nodesTestHere, nodesTestGone, common.NodesAffinityPreferred)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			names, others := requiredNodeNames(tt.workload)
			assert.Equal(t, tt.want, names)
			assert.Equal(t, tt.others, others)
		})
	}
}

// TestReadRequiredNodes checks that a node is absent only when the cluster holds it neither by name nor by
// hostname, that every node is looked up, and that a failed lookup leaves the result incomplete.
func TestReadRequiredNodes(t *testing.T) {
	ctx := context.Background()
	byLabel := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other-name", Labels: map[string]string{v1.K8sHostName: "node-labelled"}}}
	data := func() *k8sfake.Clientset {
		return k8sfake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}}, byLabel)
	}
	failing := func(verb string) *k8sfake.Clientset {
		client := data()
		client.PrependReactor(verb, "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("unavailable")
		})
		return client
	}
	three := nodesTestWorkloadOf(nodesTestHere+" node-labelled "+nodesTestGone, "")

	got := readRequiredNodes(ctx, data(), nodesTestCluster, three)
	assert.Equal(t, requiredNodes{cluster: nodesTestCluster, names: []string{nodesTestHere, "node-labelled", nodesTestGone},
		absent: []string{nodesTestGone}, complete: true}, got)

	assert.Equal(t, requiredNodes{names: []string{nodesTestGone}}, readRequiredNodes(ctx, nil, nodesTestCluster, nodesTestWorkloadOf(nodesTestGone, "")))
	assert.Equal(t, requiredNodes{}, readRequiredNodes(ctx, data(), nodesTestCluster, nodesTestWorkloadOf("", "")))

	got = readRequiredNodes(ctx, failing("get"), nodesTestCluster, three)
	assert.False(t, got.complete)
	assert.Empty(t, got.absent)
	got = readRequiredNodes(ctx, failing("list"), nodesTestCluster, three)
	assert.False(t, got.complete)
	assert.Empty(t, got.absent)

	// A limited page may be empty while a later page holds the node.
	paged := data()
	paged.PrependReactor("list", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if list, ok := action.(k8stesting.ListActionImpl); ok && list.ListOptions.Limit > 0 {
			return true, &corev1.NodeList{ListMeta: metav1.ListMeta{Continue: "more"}}, nil
		}
		return false, nil, nil
	})
	got = readRequiredNodes(ctx, paged, nodesTestCluster, nodesTestWorkloadOf("node-labelled", ""))
	assert.True(t, got.complete)
	assert.Empty(t, got.absent)

	// A node on which no pod runs, when it is not looked up, leaves the nodes the workload must run on complete.
	unknown := data()
	unknown.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if get, ok := action.(k8stesting.GetAction); ok && get.GetName() == "node-unknown" {
			return true, nil, errors.New("unavailable")
		}
		return false, nil, nil
	})
	twoLabels := nodesTestWorkloadOf(nodesTestGone+" node-unknown", "")
	twoLabels.Spec.CustomerLabels[v1.K8sHostName] = nodesTestGone
	got = readRequiredNodes(ctx, unknown, nodesTestCluster, twoLabels)
	assert.True(t, got.complete)
	assert.Equal(t, []string{nodesTestGone}, got.absent)
	assert.NotEmpty(t, got.sentence())
	twoLabels.Spec.CustomerLabels[v1.K8sHostName] = "node-unknown"
	got = readRequiredNodes(ctx, unknown, nodesTestCluster, twoLabels)
	assert.False(t, got.complete)
	assert.Empty(t, got.sentence())

	// More nodes than are looked up one by one are all looked up.
	var many []string
	held := []runtime.Object{byLabel}
	for i := 0; i < requiredNodeLimit; i++ {
		many = append(many, fmt.Sprintf("node-%d", i))
		held = append(held, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: many[i]}})
	}
	beyond := nodesTestWorkloadOf(strings.Join(many, " ")+" node-labelled "+nodesTestGone, "")
	got = readRequiredNodes(ctx, k8sfake.NewSimpleClientset(held...), nodesTestCluster, beyond)
	assert.True(t, got.complete)
	assert.Equal(t, []string{nodesTestGone}, got.absent)
	assert.Empty(t, got.sentence())

	many = append(many, nodesTestGone)
	got = readRequiredNodes(ctx, data(), nodesTestCluster, nodesTestWorkloadOf(strings.Join(many, " "), ""))
	assert.True(t, got.complete)
	assert.Equal(t, many, got.absent)
	assert.NotEmpty(t, got.sentence())

	got = readRequiredNodes(ctx, failing("list"), nodesTestCluster, beyond)
	assert.False(t, got.complete)
	assert.Empty(t, got.absent)
}

// TestRequiredNodesWords checks the evidence line and the fixed sentence of the nodes a workload must run on.
func TestRequiredNodesWords(t *testing.T) {
	tests := []struct {
		name     string
		nodes    requiredNodes
		line     string
		sentence string
	}{
		{name: "no required node", nodes: requiredNodes{complete: true}},
		{name: "one node, there", nodes: requiredNodes{cluster: "c", names: []string{"a"}, complete: true},
			line: "the workload must run on node a, as it specifies"},
		{name: "one node, absent", nodes: requiredNodes{cluster: "c", names: []string{"a"}, absent: []string{"a"}, complete: true},
			line: "the workload must run on node a, as it specifies; a is not in cluster c",
			sentence: "It cannot start: it must run on node a, which is not in cluster c.\n" +
				"It starts only if a node of that name joins the cluster; otherwise create it again without a specified node, " +
				"or with one that is in the cluster."},
		{name: "two nodes, absent", nodes: requiredNodes{cluster: "c", names: []string{"a", "b"}, absent: []string{"a", "b"}, complete: true},
			line: "the workload must run on one of nodes a, b, as it specifies; a, b are not in cluster c",
			sentence: "It cannot start: it must run on one of nodes a, b, none of which is in cluster c.\n" +
				"It starts only if a node of one of those names joins the cluster; otherwise create it again without specified nodes, " +
				"or with ones that are in the cluster."},
		{name: "a node of one label only, absent", nodes: requiredNodes{cluster: "c", names: []string{"a"}, others: []string{"b"},
			absent: []string{"b"}, complete: true},
			line: "the workload must run on node a, as it specifies"},
		{name: "no node in common", nodes: requiredNodes{cluster: "c", others: []string{"a", "b"}, absent: []string{"b"}, complete: true},
			line:     "the workload must run on a node that both its specified nodes and its kubernetes.io/hostname label name: they name no node in common",
			sentence: nodesTestDisjoint},
		{name: "no node in common, not looked up", nodes: requiredNodes{others: []string{"a", "b"}},
			line:     "the workload must run on a node that both its specified nodes and its kubernetes.io/hostname label name: they name no node in common",
			sentence: nodesTestDisjoint},
		{name: "one absent, one not looked up", nodes: requiredNodes{cluster: "c", names: []string{"a", "b"}, absent: []string{"a"}},
			line: "the workload must run on one of nodes a, b, as it specifies; a is not in cluster c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.line, tt.nodes.line())
			assert.Equal(t, tt.sentence, tt.nodes.sentence())
		})
	}
}

// TestAWorkloadIsNotCreatedOnAnAbsentRequiredNode checks that a workload that must run on a node that is not
// in the cluster of its workspace is rejected on creation, and that any other workload is created.
func TestAWorkloadIsNotCreatedOnAnAbsentRequiredNode(t *testing.T) {
	user, role := genMockUser(), genMockRole()
	workspace := genMockWorkspace(nodesTestCluster, "")
	data := k8sfake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}})
	var many []string
	for i := 0; i < requiredNodeLimit; i++ {
		many = append(many, fmt.Sprintf("node-%d", i))
		require.NoError(t, data.Tracker().Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: many[i]}}))
	}
	manager := commonutils.NewObjectManager()
	require.NoError(t, manager.Add(nodesTestCluster,
		k8sclient.NewClientFactoryWithOnlyClient(context.Background(), nodesTestCluster, data)))
	newWorkload := func(cluster, nodes, affinity string) *v1.Workload {
		w := genMockWorkload(cluster, workspace.Name)
		if cluster == "" {
			delete(w.Labels, v1.ClusterIdLabel)
		}
		if nodes != "" {
			w.Spec.CustomerLabels = map[string]string{common.SpecifiedNodes: nodes}
			v1.SetAnnotation(w, v1.NodesAffinityAnnotation, affinity)
		}
		return w
	}
	withHostnames := func(nodes, hostnames string) *v1.Workload {
		w := newWorkload(nodesTestCluster, nodes, common.NodesAffinityRequired)
		w.Spec.CustomerLabels[v1.K8sHostName] = hostnames
		return w
	}
	lostWorkspace := newWorkload("", nodesTestGone, common.NodesAffinityRequired)
	lostWorkspace.Spec.Workspace = "workspace-unknown"
	gone := "the specified node " + nodesTestGone + " is not in cluster " + nodesTestCluster +
		": remove it or choose a node that is in the cluster"

	tests := []struct {
		name     string
		workload *v1.Workload
		want     string
	}{
		{name: "an absent required node", workload: newWorkload(nodesTestCluster, nodesTestGone, common.NodesAffinityRequired), want: gone},
		{name: "the cluster of the workspace", workload: newWorkload("", nodesTestGone, common.NodesAffinityRequired), want: gone},
		{name: "one of two required nodes absent",
			workload: newWorkload(nodesTestCluster, nodesTestHere+" "+nodesTestGone+" node-lost", common.NodesAffinityRequired),
			want: "the specified nodes " + nodesTestGone + ", node-lost are not in cluster " + nodesTestCluster +
				": remove them or choose nodes that are in the cluster"},
		{name: "an absent node after more nodes than are looked up one by one",
			workload: newWorkload(nodesTestCluster, strings.Join(many, " ")+" "+nodesTestGone, common.NodesAffinityRequired), want: gone},
		{name: "more required nodes than are looked up one by one, all there",
			workload: newWorkload(nodesTestCluster, strings.Join(many, " ")+" "+nodesTestHere, common.NodesAffinityRequired)},
		{name: "an absent node of the hostname label", workload: withHostnames(nodesTestHere, nodesTestHere+" "+nodesTestGone), want: gone},
		{name: "no node in both labels", workload: withHostnames(nodesTestHere, many[0]),
			want: "the specified nodes and the kubernetes.io/hostname label name no node in common: name a node in both, or remove one of the two"},
		{name: "a node in both labels", workload: withHostnames(nodesTestHere+" "+many[0], nodesTestHere)},
		{name: "a required node that is there", workload: newWorkload(nodesTestCluster, nodesTestHere, common.NodesAffinityRequired)},
		{name: "an absent preferred node", workload: newWorkload(nodesTestCluster, nodesTestGone, common.NodesAffinityPreferred)},
		{name: "no specified node", workload: newWorkload(nodesTestCluster, "", "")},
		{name: "a cluster that is not reachable", workload: newWorkload("cluster-unknown", nodesTestGone, common.NodesAffinityRequired)},
		{name: "a workspace that is not found", workload: lostWorkspace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrlClient := ctrlruntimefake.NewClientBuilder().WithObjects(user, role, workspace).
				WithScheme(scheme.Scheme).WithStatusSubresource(tt.workload).Build()
			h := Handler{Client: ctrlClient, clientSet: k8sfake.NewSimpleClientset(), clientManager: manager,
				accessController: authority.NewAccessController(ctrlClient)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set(common.UserId, user.Name)
			c.Set(common.UserName, v1.GetUserName(user))
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

			_, err := h.createWorkloadImpl(c, tt.workload, user, []*v1.Role{role})
			created := h.Get(context.Background(), client.ObjectKey{Name: tt.workload.Name}, &v1.Workload{}) == nil
			if tt.want == "" {
				assert.NoError(t, err)
				assert.True(t, created)
				return
			}
			assert.ErrorContains(t, err, tt.want)
			assert.False(t, created)
		})
	}
}

// TestAWorkloadWhoseLabelsNameNoCommonNodeIsToldSo checks that a Pending workload whose specified nodes and
// hostname label name no node in common is told so, whether or not its cluster is looked up.
func TestAWorkloadWhoseLabelsNameNoCommonNodeIsToldSo(t *testing.T) {
	w := nodesTestWorkloadOf(nodesTestHere, common.NodesAffinityRequired)
	w.Spec.CustomerLabels[v1.K8sHostName] = "node-other"
	h := nodesTestHandler(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-other"}})
	assert.Equal(t, nodesTestDisjoint, h.resolvePendingReason(context.Background(), w, "", "", false))
	assert.Equal(t, nodesTestDisjoint, (&Handler{}).requiredNodesReason(context.Background(), w))
}

// TestAPreheatWorkloadTakesTheNodesAffinityOfItsMainWorkload checks that a preheat workload states the
// affinity to the specified nodes that its main workload states, and none when the main workload states none.
func TestAPreheatWorkloadTakesTheNodesAffinityOfItsMainWorkload(t *testing.T) {
	user, role := genMockUser(), genMockRole()
	workspace := genMockWorkspace(nodesTestCluster, "")
	workspace.Status.AvailableReplica = 2
	data := k8sfake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodesTestHere}})
	manager := commonutils.NewObjectManager()
	require.NoError(t, manager.Add(nodesTestCluster,
		k8sclient.NewClientFactoryWithOnlyClient(context.Background(), nodesTestCluster, data)))

	tests := []struct {
		name     string
		nodes    string
		affinity *string
		replica  int
	}{
		{name: "preferred, on an absent node", nodes: nodesTestGone, affinity: pointer.String(common.NodesAffinityPreferred), replica: 2},
		{name: "required, on a node that is there", nodes: nodesTestHere, affinity: pointer.String(common.NodesAffinityRequired), replica: 1},
		{name: "stated as empty", affinity: pointer.String(""), replica: 2},
		{name: "not stated", replica: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main := genMockWorkload(nodesTestCluster, workspace.Name)
			query := &view.CreateWorkloadRequest{NodesAffinity: tt.affinity}
			if tt.nodes != "" {
				main.Spec.CustomerLabels = map[string]string{common.SpecifiedNodes: tt.nodes}
				query.SpecifiedNodes = []string{tt.nodes}
			}
			if tt.affinity != nil {
				v1.SetAnnotation(main, v1.NodesAffinityAnnotation, *tt.affinity)
			}
			ctrlClient := ctrlruntimefake.NewClientBuilder().WithObjects(user, role, workspace).
				WithScheme(scheme.Scheme).WithStatusSubresource(&v1.Workload{}).Build()
			h := Handler{Client: ctrlClient, clientSet: k8sfake.NewSimpleClientset(), clientManager: manager,
				accessController: authority.NewAccessController(ctrlClient)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set(common.UserId, user.Name)
			c.Set(common.UserName, v1.GetUserName(user))
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)

			preheat, err := h.createPreheatWorkload(c, main, query, "image:v1", user, []*v1.Role{role})
			require.NoError(t, err)
			affinity, stated := preheat.Annotations[v1.NodesAffinityAnnotation]
			assert.Equal(t, tt.affinity != nil, stated)
			if tt.affinity != nil {
				assert.Equal(t, *tt.affinity, affinity)
			}
			assert.Equal(t, tt.replica, preheat.Spec.Resources[0].Replica)
		})
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

var reportNow = time.Unix(1_800_000_000, 0)

// seriesOf returns the values of the series of c whose labels include want, without creating
// any series.
func seriesOf(t *testing.T, c prometheus.Collector, want map[string]string) []float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(c))
	mfs, err := reg.Gather()
	require.NoError(t, err)
	var values []float64
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			matched := true
			for k, v := range want {
				if got[k] != v {
					matched = false
					break
				}
			}
			if matched {
				values = append(values, m.GetGauge().GetValue())
			}
		}
	}
	return values
}

func seriesValue(t *testing.T, c prometheus.Collector, want map[string]string) (float64, bool) {
	t.Helper()
	values := seriesOf(t, c, want)
	require.LessOrEqual(t, len(values), 1, "labels %v match more than one series", want)
	if len(values) == 0 {
		return 0, false
	}
	return values[0], true
}

func externalTestWorkspace(name, cluster string) *v1.Workspace {
	return &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr},
		},
		Spec: v1.WorkspaceSpec{Cluster: cluster, NodeFlavor: "flavor-a"},
	}
}

type vkOption func(*corev1.Node)

func vkReady(ready bool) vkOption {
	return func(n *corev1.Node) {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	}
}

func vkCordoned() vkOption {
	return func(n *corev1.Node) { n.Spec.Unschedulable = true }
}

func vkLabel(key, value string) vkOption {
	return func(n *corev1.Node) { n.Labels[key] = value }
}

func vkAge(age time.Duration) vkOption {
	return func(n *corev1.Node) { n.CreationTimestamp = metav1.NewTime(reportNow.Add(-age)) }
}

func testVirtualKubelet(name, workspace string, opts ...vkOption) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:              name,
		CreationTimestamp: metav1.NewTime(reportNow.Add(-time.Hour)),
		Labels: map[string]string{
			v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue,
			v1.ExternalProviderLabel:      "provider-a",
			v1.ExternalWorkspaceLabel:     workspace,
		},
	}}
	vkReady(true)(n)
	for _, o := range opts {
		o(n)
	}
	return n
}

func testExternalAdminNode(name, cluster, workspace string, age time.Duration) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(reportNow.Add(-age))},
		Spec: v1.NodeSpec{
			Cluster:       pointer.String(cluster),
			Workspace:     pointer.String(workspace),
			LifecycleMode: v1.NodeLifecycleExternal,
			ExternalRef:   &v1.NodeExternalRef{Provider: "provider-a", AllocationId: name, Generation: 1},
		},
	}
}

// newExternalNodeReporterForTest wires a reporter whose cluster has a started and synced node
// informer over k8sNodes, and whose SaFE objects are objs.
func newExternalNodeReporterForTest(t *testing.T, cluster string, k8sNodes []*corev1.Node,
	objs ...client.Object) (*externalNodeReporter, *k8sfake.Clientset) {
	t.Helper()
	viper.Set("external_execution.enabled", true)
	t.Cleanup(func() { viper.Set("external_execution.enabled", false) })

	r := newNodeK8sReconciler(t, objs...)
	runtimeObjs := make([]runtime.Object, 0, len(k8sNodes))
	for _, n := range k8sNodes {
		runtimeObjs = append(runtimeObjs, n)
	}
	cs := k8sfake.NewSimpleClientset(runtimeObjs...)
	factory := commonclient.NewClientFactoryForTestWithInformer(cluster, cs)
	factory.SharedInformerFactory().Core().V1().Nodes().Informer()
	factory.StartInformer()
	require.True(t, factory.WaitForCacheSync(10*time.Second))
	t.Cleanup(func() { _ = factory.Release() })
	require.NoError(t, r.clientManager.Add(cluster, factory))
	r.startedNodeInformers[cluster] = factory

	e := newExternalNodeReporter(r)
	e.now = func() time.Time { return reportNow }
	r.externalNodes = e
	t.Cleanup(func() { rmmetrics.DeleteExternalNodeClusterSeries(cluster) })
	return e, cs
}

func nodeCount(t *testing.T, cluster, workspace, state string) float64 {
	t.Helper()
	v, ok := seriesValue(t, rmmetrics.ExternalNodes,
		map[string]string{"cluster": cluster, "workspace": workspace, "state": state})
	require.True(t, ok, "no safe_external_nodes series for %s/%s/%s", cluster, workspace, state)
	return v
}

func mismatchCount(t *testing.T, cluster, kind string) float64 {
	t.Helper()
	v, ok := seriesValue(t, rmmetrics.ExternalNodeCRMismatch, map[string]string{"cluster": cluster, "kind": kind})
	require.True(t, ok, "no safe_external_node_cr_mismatch series for %s/%s", cluster, kind)
	return v
}

func leaseMin(t *testing.T, cluster, workspace string) (float64, bool) {
	t.Helper()
	return seriesValue(t, rmmetrics.ExternalNodeLeaseRemainingMin,
		map[string]string{"cluster": cluster, "workspace": workspace})
}

func TestExternalNodeReportStates(t *testing.T) {
	const cluster = "cluster-states"
	nodes := []*corev1.Node{
		testVirtualKubelet("node-1", "team-a"),
		testVirtualKubelet("node-2", "team-a"),
		testVirtualKubelet("node-3", "team-a", vkReady(false)),
		testVirtualKubelet("node-4", "team-a", vkCordoned()),
		// Cordoned and not ready: counted once, as cordoned.
		testVirtualKubelet("node-5", "team-a", vkCordoned(), vkReady(false)),
		// No Ready condition at all is not ready.
		testVirtualKubelet("node-6", "team-a", func(n *corev1.Node) { n.Status.Conditions = nil }),
		// A virtual kubelet of a workspace that is not external, and a native node, are not counted.
		testVirtualKubelet("node-7", "team-native"),
		{ObjectMeta: metav1.ObjectMeta{Name: "node-8"}},
	}
	objs := []client.Object{
		externalTestWorkspace("team-a", cluster),
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-native"}, Spec: v1.WorkspaceSpec{Cluster: cluster}},
	}
	for _, n := range nodes[:7] {
		objs = append(objs, testExternalAdminNode(n.Name, cluster, n.Labels[v1.ExternalWorkspaceLabel], time.Hour))
	}
	e, _ := newExternalNodeReporterForTest(t, cluster, nodes, objs...)

	e.runOnce(context.Background())

	require.Equal(t, float64(2), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeReady))
	require.Equal(t, float64(2), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeNotReady))
	require.Equal(t, float64(2), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeCordoned))
	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"workspace": "team-native"}))
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
	// No node carries a lease end: the workspace has no lease series.
	_, ok := leaseMin(t, cluster, "team-a")
	require.False(t, ok)
}

func TestExternalNodeReportStateDropsToZero(t *testing.T) {
	const cluster = "cluster-zero"
	e, cs := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a", vkReady(false))},
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-1", cluster, "team-a", time.Hour))
	e.runOnce(context.Background())
	require.Equal(t, float64(1), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeNotReady))

	updated := testVirtualKubelet("node-1", "team-a")
	_, err := cs.CoreV1().Nodes().Update(context.Background(), updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		e.runOnce(context.Background())
		return nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeReady) == 1
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, float64(0), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeNotReady))
}

func TestExternalNodeReportLease(t *testing.T) {
	const cluster = "cluster-lease"
	end := func(d time.Duration) string { return strconv.FormatInt(reportNow.Add(d).Unix(), 10) }
	nodes := []*corev1.Node{
		testVirtualKubelet("node-1", "team-a", vkLabel(v1.ExternalLeaseEndLabel, end(2*time.Hour))),
		testVirtualKubelet("node-2", "team-a", vkLabel(v1.ExternalLeaseEndLabelLegacy, end(40*time.Minute))),
		// The current label wins over the legacy one.
		testVirtualKubelet("node-3", "team-a", vkLabel(v1.ExternalLeaseEndLabel, end(3*time.Hour)),
			vkLabel(v1.ExternalLeaseEndLabelLegacy, end(time.Minute))),
		// No label, and labels that do not parse, take no part.
		testVirtualKubelet("node-4", "team-a"),
		testVirtualKubelet("node-5", "team-a", vkLabel(v1.ExternalLeaseEndLabel, "soon")),
		testVirtualKubelet("node-6", "team-a", vkLabel(v1.ExternalLeaseEndLabel, "0")),
		// Only broken labels: no lease series.
		testVirtualKubelet("node-7", "team-b", vkLabel(v1.ExternalLeaseEndLabel, "1.5e9")),
		// An expired lease is negative.
		testVirtualKubelet("node-8", "team-c", vkLabel(v1.ExternalLeaseEndLabel, end(-5*time.Minute))),
	}
	objs := []client.Object{
		externalTestWorkspace("team-a", cluster), externalTestWorkspace("team-b", cluster),
		externalTestWorkspace("team-c", cluster),
	}
	for _, n := range nodes {
		objs = append(objs, testExternalAdminNode(n.Name, cluster, n.Labels[v1.ExternalWorkspaceLabel], time.Hour))
	}
	e, _ := newExternalNodeReporterForTest(t, cluster, nodes, objs...)

	e.runOnce(context.Background())

	v, ok := leaseMin(t, cluster, "team-a")
	require.True(t, ok)
	require.Equal(t, (40 * time.Minute).Seconds(), v)
	_, ok = leaseMin(t, cluster, "team-b")
	require.False(t, ok)
	require.Equal(t, float64(1), nodeCount(t, cluster, "team-b", rmmetrics.ExternalNodeReady))
	v, ok = leaseMin(t, cluster, "team-c")
	require.True(t, ok)
	require.Equal(t, (-5 * time.Minute).Seconds(), v)
}

func TestExternalNodeReportLeaseGoneRemovesSeries(t *testing.T) {
	const cluster = "cluster-lease-gone"
	end := strconv.FormatInt(reportNow.Add(time.Hour).Unix(), 10)
	e, cs := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a", vkLabel(v1.ExternalLeaseEndLabel, end))},
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-1", cluster, "team-a", time.Hour))
	e.runOnce(context.Background())
	_, ok := leaseMin(t, cluster, "team-a")
	require.True(t, ok)

	_, err := cs.CoreV1().Nodes().Update(context.Background(), testVirtualKubelet("node-1", "team-a"),
		metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		e.runOnce(context.Background())
		_, ok := leaseMin(t, cluster, "team-a")
		return !ok
	}, 5*time.Second, 20*time.Millisecond)
}

func TestExternalNodeReportVKWithoutCRSettles(t *testing.T) {
	const cluster = "cluster-vk-without-cr"
	nodes := []*corev1.Node{
		// Admission writes the SaFE Node within seconds: a young virtual kubelet does not count.
		testVirtualKubelet("node-1", "team-a", vkAge(5*time.Second)),
		testVirtualKubelet("node-2", "team-a", vkAge(time.Minute)),
		testVirtualKubelet("node-3", "team-a"),
	}
	e, _ := newExternalNodeReporterForTest(t, cluster, nodes,
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-3", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))

	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))
}

// A virtual kubelet is matched only by an external SaFE Node of its own cluster.
func TestExternalNodeReportVKWithoutCRIgnoresOtherNodes(t *testing.T) {
	const cluster = "cluster-vk-counterpart"
	native := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-2", CreationTimestamp: metav1.NewTime(reportNow.Add(-time.Hour))},
		Spec:       v1.NodeSpec{Cluster: pointer.String(cluster)},
	}
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{
			testVirtualKubelet("node-1", "team-a"),
			testVirtualKubelet("node-2", "team-a"),
			testVirtualKubelet("node-3", "team-a"),
		},
		externalTestWorkspace("team-a", cluster),
		// Same name, another cluster.
		testExternalAdminNode("node-1", "cluster-other", "team-a", time.Hour),
		// Same name, not external.
		native,
		testExternalAdminNode("node-3", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())

	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))
}

// Only a virtual kubelet counts as present. The orphan pass still keeps those SaFE Nodes, since a
// node of their name exists.
func TestExternalNodeReportCRWithoutVKNeedsVirtualKubelet(t *testing.T) {
	const cluster = "cluster-cr-counterpart"
	lostLabels := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-2",
		Labels: map[string]string{v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue},
	}}
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{
			testVirtualKubelet("node-1", "team-a"),
			lostLabels,
			{ObjectMeta: metav1.ObjectMeta{Name: "node-3"}},
		},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-2", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-3", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())
	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	require.NoError(t, e.r.gcOrphanedExternalAdminNodes(context.Background(), cluster))
	for _, name := range []string{"node-1", "node-2", "node-3"} {
		require.NoError(t, e.r.Get(context.Background(), client.ObjectKey{Name: name}, &v1.Node{}),
			"%s should be kept", name)
	}
}

// A virtual kubelet held by a finalizer is shutting down, not lost: its SaFE Node goes on the
// delete event, so neither side counts as a mismatch however long the finalizer takes.
func TestExternalNodeReportTerminatingVKIsPresent(t *testing.T) {
	const cluster = "cluster-vk-terminating"
	deleting := testVirtualKubelet("node-1", "team-a")
	deleting.DeletionTimestamp = &metav1.Time{Time: reportNow.Add(-time.Hour)}
	deleting.Finalizers = []string{"test/hold"}
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{deleting},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())
	e.now = func() time.Time { return reportNow.Add(10 * externalNodeMismatchSettle) }
	e.runOnce(context.Background())

	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))
}

// The orphan pass publishes the count the report would: it adds its orphans and keeps what the
// report counted, so the series does not flip between the two writers.
func TestGCOrphanedExternalAdminNodesKeepsReportedCount(t *testing.T) {
	const cluster = "cluster-one-writer"
	lostLabels := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-2",
		Labels: map[string]string{v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue},
	}}
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a"), lostLabels},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-2", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())
	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	require.NoError(t, e.r.gcOrphanedExternalAdminNodes(context.Background(), cluster))
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	require.NoError(t, e.r.Create(context.Background(), testExternalAdminNode("node-3", cluster, "team-a", time.Hour)))
	require.NoError(t, e.r.gcOrphanedExternalAdminNodes(context.Background(), cluster))
	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	e.runOnce(context.Background())
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
}

// What the last report counted can predate a rebuild of the informer: the orphan pass drops a
// SaFE Node whose virtual kubelet came back, and one that is gone, before it publishes.
func TestGCOrphanedExternalAdminNodesDropsStaleReportedCount(t *testing.T) {
	const cluster = "cluster-stale-count"
	lostLabels := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "node-1",
		Labels: map[string]string{v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue},
	}}
	e, cs := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{lostLabels, {ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-2", cluster, "team-a", time.Hour))

	e.runOnce(context.Background())
	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	_, err := cs.CoreV1().Nodes().Update(context.Background(), testVirtualKubelet("node-1", "team-a"), metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, e.r.Delete(context.Background(), &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}))
	require.NoError(t, e.r.gcOrphanedExternalAdminNodes(context.Background(), cluster))

	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
}

// A SaFE Node held by a finalizer while its virtual kubelet stays live is no counterpart, once
// its deletion is older than the settle time.
func TestExternalNodeReportVKWithoutCRCountsDeletingCR(t *testing.T) {
	const cluster = "cluster-cr-deleting"
	deleting := testExternalAdminNode("node-1", cluster, "team-a", time.Hour)
	deleting.DeletionTimestamp = &metav1.Time{Time: reportNow.Add(-10 * time.Second)}
	deleting.Finalizers = []string{"test/hold"}
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a")},
		externalTestWorkspace("team-a", cluster),
		deleting)

	e.runOnce(context.Background())
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))

	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchVKWithoutCR))
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
}

func TestExternalNodeReportCRWithoutVKSettles(t *testing.T) {
	const cluster = "cluster-cr-without-vk"
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a")},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		// Its virtual kubelet is gone, and the delete event has not removed it yet.
		testExternalAdminNode("node-2", cluster, "team-a", time.Hour),
		// Being deleted, or of another cluster: not counted.
		func() *v1.Node {
			n := testExternalAdminNode("node-3", cluster, "team-a", time.Hour)
			n.Finalizers = []string{"test/keep"}
			n.DeletionTimestamp = &metav1.Time{Time: reportNow}
			return n
		}(),
		testExternalAdminNode("node-4", "cluster-other", "team-a", time.Hour))

	e.runOnce(context.Background())
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK),
		"a SaFE Node first seen without its virtual kubelet has not settled")

	e.now = func() time.Time { return reportNow.Add(externalNodeMismatchSettle) }
	e.runOnce(context.Background())
	require.Equal(t, float64(1), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))

	// Deleted after all: the count drops to zero, and the state is not kept.
	require.NoError(t, e.r.Delete(context.Background(), &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}}))
	e.runOnce(context.Background())
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
	require.Empty(t, e.clusters[cluster].missingSince)
}

func TestGCOrphanedExternalAdminNodesReportsBeforeDelete(t *testing.T) {
	const cluster = "cluster-gc"
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a")},
		externalTestWorkspace("team-a", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-2", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-3", cluster, "team-a", time.Hour),
		// Seconds old: deleted like the others, but not counted as a mismatch.
		testExternalAdminNode("node-4", cluster, "team-a", 5*time.Second))

	require.NoError(t, e.r.gcOrphanedExternalAdminNodes(context.Background(), cluster))

	require.Equal(t, float64(2), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
	for _, name := range []string{"node-2", "node-3", "node-4"} {
		require.Error(t, e.r.Get(context.Background(), client.ObjectKey{Name: name}, &v1.Node{}),
			"%s should be deleted", name)
	}
	require.NoError(t, e.r.Get(context.Background(), client.ObjectKey{Name: "node-1"}, &v1.Node{}))

	// The next report sees what is left.
	e.runOnce(context.Background())
	require.Equal(t, float64(0), mismatchCount(t, cluster, rmmetrics.MismatchCRWithoutVK))
}

func TestExternalNodeReportWorkspaceNoLongerExternal(t *testing.T) {
	const cluster = "cluster-ws-gone"
	end := strconv.FormatInt(reportNow.Add(time.Hour).Unix(), 10)
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{
			testVirtualKubelet("node-1", "team-a", vkLabel(v1.ExternalLeaseEndLabel, end)),
			testVirtualKubelet("node-2", "team-b", vkLabel(v1.ExternalLeaseEndLabel, end)),
		},
		externalTestWorkspace("team-a", cluster), externalTestWorkspace("team-b", cluster),
		testExternalAdminNode("node-1", cluster, "team-a", time.Hour),
		testExternalAdminNode("node-2", cluster, "team-b", time.Hour))
	e.runOnce(context.Background())
	require.Len(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster, "workspace": "team-b"}), 3)

	ws := &v1.Workspace{}
	require.NoError(t, e.r.Get(context.Background(), client.ObjectKey{Name: "team-b"}, ws))
	delete(ws.Labels, v1.WorkspaceExternalLabel)
	require.NoError(t, e.r.Update(context.Background(), ws))
	e.runOnce(context.Background())

	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster, "workspace": "team-b"}))
	_, ok := leaseMin(t, cluster, "team-b")
	require.False(t, ok)
	require.Equal(t, float64(1), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeReady))
	_, ok = leaseMin(t, cluster, "team-a")
	require.True(t, ok)
}

func TestExternalNodeReportClusterRemoved(t *testing.T) {
	const cluster = "cluster-removed"
	end := strconv.FormatInt(reportNow.Add(time.Hour).Unix(), 10)
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a", vkLabel(v1.ExternalLeaseEndLabel, end))},
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-1", cluster, "team-a", time.Hour))
	e.runOnce(context.Background())
	require.NotEmpty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster}))

	// The cluster's client goes when the cluster is removed.
	require.NoError(t, e.r.clientManager.Delete(cluster))
	e.runOnce(context.Background())

	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster}))
	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodeCRMismatch, map[string]string{"cluster": cluster}))
	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodeLeaseRemainingMin, map[string]string{"cluster": cluster}))
	require.NotContains(t, e.clusters, cluster)
}

func TestExternalNodeReportKeepsSeriesWhileInformerNotStarted(t *testing.T) {
	const cluster = "cluster-rebuild"
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a")},
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-1", cluster, "team-a", time.Hour))
	e.runOnce(context.Background())

	// A client rebuild clears the informer registration until it is started again: the pass
	// publishes nothing rather than counts from a cache that is not the cluster's.
	e.r.clearNodeInformerRegistration(cluster)
	e.runOnce(context.Background())
	require.Equal(t, float64(1), nodeCount(t, cluster, "team-a", rmmetrics.ExternalNodeReady))
}

func TestExternalNodeReportDisabled(t *testing.T) {
	const cluster = "cluster-disabled"
	e, _ := newExternalNodeReporterForTest(t, cluster,
		[]*corev1.Node{testVirtualKubelet("node-1", "team-a")},
		externalTestWorkspace("team-a", cluster), testExternalAdminNode("node-1", cluster, "team-a", time.Hour))
	e.runOnce(context.Background())
	require.NotEmpty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster}))

	viper.Set("external_execution.enabled", false)
	e.runOnce(context.Background())
	require.Empty(t, seriesOf(t, rmmetrics.ExternalNodes, map[string]string{"cluster": cluster}))
}

func TestExternalNodeReporterNeedsLeader(t *testing.T) {
	require.True(t, (&externalNodeReporter{}).NeedLeaderElection())
}

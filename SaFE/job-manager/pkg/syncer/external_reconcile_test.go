/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spf13/viper"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
)

var reconcileT0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// reconcileEnv is an external reconciler over one cluster backed by fake clients.
type reconcileEnv struct {
	e      *externalReconciler
	admin  ctrlclient.Client
	cs     *k8sfake.Clientset
	now    time.Time
	prs    []objectRef
	prErr  error
	meshes map[string]objectRef
	// meshLists counts the lists of MonarchMeshes.
	meshLists int
}

func newReconcileEnv(t *testing.T, cluster string, adminObjs []ctrlclient.Object, dataObjs ...runtime.Object) *reconcileEnv {
	t.Helper()
	env := &reconcileEnv{now: reconcileT0}
	env.admin = ctrlfake.NewClientBuilder().WithScheme(syncerScheme(t)).WithObjects(adminObjs...).Build()
	env.cs = k8sfake.NewSimpleClientset(dataObjs...)
	managers := commonutils.NewObjectManager()
	assert.NilError(t, managers.Add(cluster, &ClusterClientSets{
		name:              cluster,
		dataClientFactory: commonclient.NewClientFactoryWithOnlyClient(context.Background(), cluster, env.cs),
		resourceInformers: commonutils.NewObjectManager(),
	}))
	env.e = newExternalReconciler(&SyncerReconciler{Client: env.admin, clusterClientSets: managers})
	env.e.now = func() time.Time { return env.now }
	env.e.listProvisioningRequests = func(context.Context, *ClusterClientSets) ([]objectRef, error) {
		return env.prs, env.prErr
	}
	env.e.listMeshOwners = func(context.Context, *ClusterClientSets) (map[string]objectRef, error) {
		env.meshLists++
		return env.meshes, nil
	}
	return env
}

// meshPod is a pod a MonarchMesh made, before the syncer stamps its workload.
func meshPod(name, namespace, mesh string, phase corev1.PodPhase, opts ...podOpt) *corev1.Pod {
	p := dataPod(name, namespace, "", phase, opts...)
	p.Labels = map[string]string{monarchMeshLabel: mesh}
	return p
}

func clusterWorkspace(name, cluster string, external bool) *v1.Workspace {
	ws := testWorkspace(name, external)
	ws.Spec.Cluster = cluster
	return ws
}

func clusterWorkload(name, cluster, workspace string, records ...v1.WorkloadPod) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		UID:    apitypes.UID(name + "-uid"),
		Labels: map[string]string{v1.ClusterIdLabel: cluster},
	}}
	w.Spec.Workspace = workspace
	w.Status.Phase = v1.WorkloadRunning
	w.Status.Pods = records
	v1.SetAnnotation(w, v1.WorkloadDispatchedAnnotation, reconcileT0.Add(-time.Hour).Format(time.RFC3339))
	return w
}

type podOpt func(*corev1.Pod)

func onNode(node string) podOpt { return func(p *corev1.Pod) { p.Spec.NodeName = node } }

func withGPU(n int64) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
			common.AmdGpu: *resource.NewQuantity(n, resource.DecimalSI),
		}
	}
}

func deleting() podOpt {
	return func(p *corev1.Pod) {
		p.DeletionTimestamp = &metav1.Time{Time: reconcileT0}
		p.Finalizers = []string{"test/hold"}
	}
}

func createdAt(at time.Time) podOpt {
	return func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(at) }
}

func finishedAt(at time.Time) podOpt {
	return func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(at)}}}}
	}
}

func dataPod(name, namespace, workload string, phase corev1.PodPhase, opts ...podOpt) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			UID:               apitypes.UID(name + "-uid"),
			Labels:            map[string]string{v1.WorkloadIdLabel: workload},
			CreationTimestamp: metav1.NewTime(reconcileT0.Add(-time.Hour)),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{Phase: phase},
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

func virtualNode(name, workspace string, created time.Time) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: name,
		Labels: map[string]string{
			v1.VirtualKubeletTypeLabelKey: v1.VirtualKubeletTypeLabelValue,
			v1.ExternalProviderLabel:      "provider-a",
			v1.ExternalWorkspaceLabel:     workspace,
		},
		CreationTimestamp: metav1.NewTime(created),
	}}
}

func podTemplate(name, namespace, workload string) *corev1.PodTemplate {
	return &corev1.PodTemplate{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: namespace, UID: apitypes.UID(name + "-uid"),
		Labels: map[string]string{v1.WorkloadIdLabel: workload},
	}}
}

func gaugeValue(g *prometheus.GaugeVec, labels ...string) float64 {
	return testutil.ToFloat64(g.WithLabelValues(labels...))
}

// The scenario holds one of each mismatch and orphan kind, pods that split
// the budget, and an idle node; the passes a period apart show each settle time.
func TestExternalReconcileReport(t *testing.T) {
	const cluster = "cluster-r"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning},
		v1.WorkloadPod{PodId: "pod-2", PodUid: "pod-2-uid", Phase: corev1.PodPending},
		v1.WorkloadPod{PodId: "pod-3", PodUid: "pod-3-uid", Phase: corev1.PodPending},
		v1.WorkloadPod{PodId: "pod-6", Phase: corev1.PodSucceeded},
	)
	ended := clusterWorkload("workload-ended", cluster, "team-a")
	ended.Status.Phase = v1.WorkloadSucceeded
	native := clusterWorkload("workload-native", cluster, "team-b")
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{
			clusterWorkspace("team-a", cluster, true), clusterWorkspace("team-b", cluster, false),
			live, ended, native,
		},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning, onNode("vk-node-1"), withGPU(8)),
		// The record says Pending.
		dataPod("pod-3", "team-a", "workload-live", corev1.PodRunning, onNode("vk-node-1")),
		// No record, created long ago, waits for a node.
		dataPod("pod-4", "team-a", "workload-live", corev1.PodPending, withGPU(8)),
		// No record, but only seconds old.
		dataPod("pod-5", "team-a", "workload-live", corev1.PodPending, withGPU(4),
			createdAt(reconcileT0.Add(-5*time.Second))),
		dataPod("pod-old", "team-a", "workload-ended", corev1.PodSucceeded, onNode("vk-node-2"),
			finishedAt(reconcileT0.Add(-3*time.Minute))),
		dataPod("pod-gone", "team-a", "workload-missing", corev1.PodPending),
		dataPod("pod-native", "team-b", "workload-native", corev1.PodRunning, onNode("node-n"), withGPU(8)),
		virtualNode("vk-node-1", "team-a", reconcileT0.Add(-time.Hour)),
		virtualNode("vk-node-2", "team-a", reconcileT0.Add(-time.Hour)),
		virtualNode("vk-node-3", "team-b", reconcileT0.Add(-time.Hour)),
		podTemplate("pt-ended", "team-a", "workload-ended"),
		podTemplate("pt-live", "team-a", "workload-live"),
	)
	env.prs = []objectRef{
		{namespace: "team-a", name: "pr-missing", uid: "pr-missing-uid", workloadId: "workload-missing"},
		{namespace: "team-a", name: "pr-live", uid: "pr-live-uid", workloadId: "workload-live"},
	}

	env.e.runOnce(context.Background())
	// Only a mismatch whose start the objects show counts at once.
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInVK), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchPhaseDiff), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPod), 0.0)

	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 2.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInVK), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchPhaseDiff), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPod), 0.0)

	env.now = reconcileT0.Add(2 * time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPod), 2.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPodTemplate), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanProvisioningRequest), 1.0)

	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Running"), 2.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Pending"), 3.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Succeeded"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Failed"), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetRunning), 8.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetWaiting), 12.0)
	// vk-node-2 carries only an ended pod, whose container finished 3 minutes
	// before the first pass.
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-a"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalNodeIdleOldestSeconds, cluster, "team-a"), (5 * time.Minute).Seconds())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(env.now.Unix()))

	// The native workspace has no series.
	assert.Equal(t, dropSeries(jmmetrics.ExternalDataplanePods, prometheus.Labels{"workspace": "team-b"}), 0)
	assert.Equal(t, dropSeries(jmmetrics.ExternalIdleNodes, prometheus.Labels{"workspace": "team-b"}), 0)

	// It only reads the data plane.
	for _, action := range env.cs.Actions() {
		assert.Equal(t, action.GetVerb(), "list", action.GetResource().Resource)
	}
	got := &v1.Workload{}
	assert.NilError(t, env.admin.Get(context.Background(), ctrlclient.ObjectKey{Name: "workload-live"}, got))
	assert.Equal(t, len(got.Status.Pods), 4)
	assert.Equal(t, got.Status.Pods[2].Phase, corev1.PodPending)
}

// A node becomes idle when its last pod goes: from then on, not from its
// creation, even when the pod left no trace.
func TestExternalReconcileIdleSinceLastBusyPass(t *testing.T) {
	const cluster = "cluster-idle"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning, onNode("vk-node-1")),
		virtualNode("vk-node-1", "team-a", reconcileT0.Add(-time.Hour)),
	)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-a"), 0.0)

	assert.NilError(t, env.cs.CoreV1().Pods("team-a").Delete(context.Background(), "pod-1", metav1.DeleteOptions{}))
	env.now = reconcileT0.Add(3 * time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-a"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalNodeIdleOldestSeconds, cluster, "team-a"), (3 * time.Minute).Seconds())
}

// A mesh pod the syncer has not labelled with its workload, as when its event
// stream is broken, is still seen: through its MonarchMesh it is counted,
// keeps its node busy and matches its record; with no mesh it is an orphan.
func TestExternalReconcileSeesUnlabelledMeshPods(t *testing.T) {
	const cluster = "cluster-mesh"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-m", PodUid: "pod-m-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{
			clusterWorkspace("team-a", cluster, true), clusterWorkspace("team-b", cluster, false), live,
		},
		meshPod("pod-m", "team-a", "mesh-a", corev1.PodRunning, onNode("vk-node-1"), withGPU(2)),
		meshPod("pod-lost", "team-a", "mesh-gone", corev1.PodPending),
		meshPod("pod-native", "team-b", "mesh-b", corev1.PodRunning),
		virtualNode("vk-node-1", "team-a", reconcileT0.Add(-time.Hour)),
	)
	env.meshes = map[string]objectRef{
		"team-a/mesh-a": {namespace: "team-a", name: "mesh-a", workloadId: "workload-live"},
	}
	for i := 0; i < 3; i++ {
		env.now = reconcileT0.Add(time.Duration(i) * time.Minute)
		env.e.runOnce(context.Background())
	}
	assert.Equal(t, env.meshLists, 3)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Running"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Pending"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetRunning), 2.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-a"), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInVK), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPod), 1.0)
	assert.Equal(t, dropSeries(jmmetrics.ExternalDataplanePods, prometheus.Labels{"cluster": cluster, "workspace": "team-b"}), 0)

	// Without an unlabelled mesh pod in an external workspace, meshes are not listed.
	for _, name := range []string{"pod-m", "pod-lost"} {
		assert.NilError(t, env.cs.CoreV1().Pods("team-a").Delete(context.Background(), name, metav1.DeleteOptions{}))
	}
	env.e.runOnce(context.Background())
	assert.Equal(t, env.meshLists, 3)
}

func ofRun(uid string) podOpt {
	return func(p *corev1.Pod) { p.Labels[v1.WorkloadUidLabel] = uid }
}

// The objects of an earlier workload of the same name, which the syncer
// ignores, are orphans, not pods missing from SaFE; those of the current run,
// of the run it adopted, and those that carry no run are its own.
func TestExternalReconcileTellsEarlierRunsApart(t *testing.T) {
	const cluster = "cluster-rerun"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-now", Phase: corev1.PodRunning},
		v1.WorkloadPod{PodId: "pod-adopted", Phase: corev1.PodRunning},
		v1.WorkloadPod{PodId: "pod-plain", Phase: corev1.PodRunning},
		v1.WorkloadPod{PodId: "pod-mesh", Phase: corev1.PodRunning})
	live.Annotations = map[string]string{v1.WorkloadAdoptUidAnnotation: "adopted-uid"}
	staleTemplate := podTemplate("pt-old", "team-a", "workload-live")
	staleTemplate.Labels[v1.WorkloadUidLabel] = "old-uid"
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-now", "team-a", "workload-live", corev1.PodRunning, ofRun("workload-live-uid")),
		dataPod("pod-adopted", "team-a", "workload-live", corev1.PodRunning, ofRun("adopted-uid")),
		dataPod("pod-plain", "team-a", "workload-live", corev1.PodRunning),
		dataPod("pod-old", "team-a", "workload-live", corev1.PodRunning, ofRun("old-uid")),
		meshPod("pod-mesh", "team-a", "mesh-old", corev1.PodRunning),
		staleTemplate,
		podTemplate("pt-now", "team-a", "workload-live"),
	)
	env.meshes = map[string]objectRef{"team-a/mesh-old": {
		namespace: "team-a", name: "mesh-old", workloadId: "workload-live", workloadUid: "old-uid"}}
	env.prs = []objectRef{
		{namespace: "team-a", name: "pr-old", workloadId: "workload-live", workloadUid: "old-uid"},
		{namespace: "team-a", name: "pr-now", workloadId: "workload-live", workloadUid: "workload-live-uid"},
	}
	for i := 0; i < 3; i++ {
		env.now = reconcileT0.Add(time.Duration(i) * time.Minute)
		env.e.runOnce(context.Background())
	}
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchPhaseDiff), 0.0)
	// The record of pod-mesh is the current run's, and its pod is not.
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInVK), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPod), 2.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanPodTemplate), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalOrphans, cluster, jmmetrics.OrphanProvisioningRequest), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Running"), 5.0)
}

// SaFE's side is the pod records in the database when the status is offloaded.
func TestExternalReconcileReadsRecordsFromDB(t *testing.T) {
	const cluster = "cluster-db"
	live := clusterWorkload("workload-live", cluster, "team-a")
	v1.SetAnnotation(live, v1.WorkloadStatusOffloadAnnotation, v1.TrueStr)
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning),
	)
	ctrl := gomock.NewController(t)
	mockDB := mockclient.NewMockInterface(ctrl)
	mockDB.EXPECT().ListWorkloadPods(gomock.Any(), "workload-live", "workload-live-uid").Return([]*dbclient.WorkloadPod{
		dbclient.WorkloadPodFromV1("workload-live", "workload-live-uid", 1,
			&v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning}),
		dbclient.WorkloadPodFromV1("workload-live", "workload-live-uid", 1,
			&v1.WorkloadPod{PodId: "pod-9", PodUid: "pod-9-uid", Phase: corev1.PodRunning}),
	}, nil).Times(2)
	mockDB.EXPECT().ListWorkloadDispatchNodes(gomock.Any(), "workload-live", "workload-live-uid").Return(nil, nil).Times(2)
	viper.Reset()
	viper.Set("db.enable", true)
	t.Cleanup(viper.Reset)
	env.e.r.dbClient = mockDB

	env.e.runOnce(context.Background())
	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInVK), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchPhaseDiff), 0.0)
}

// A pass that fails at any read leaves the last good values and success time;
// the next good pass reports a value that dropped as zero.
func TestExternalReconcileFailedPassKeepsLastValues(t *testing.T) {
	const cluster = "cluster-fail"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning, onNode("vk-node-1"), withGPU(8)),
	)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetRunning), 8.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))

	assert.NilError(t, env.cs.CoreV1().Pods("team-a").Delete(context.Background(), "pod-1", metav1.DeleteOptions{}))
	// The last list of the pass fails.
	env.prErr = errors.New("connection refused")
	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(context.Background())
	// The first list of the pass fails.
	env.prErr = nil
	env.cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	env.now = reconcileT0.Add(2 * time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetRunning), 8.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Running"), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))

	env.cs.ReactionChain = env.cs.ReactionChain[1:]
	env.now = reconcileT0.Add(3 * time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetRunning), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalDataplanePods, cluster, "team-a", "Running"), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(env.now.Unix()))
}

// A pod the syncer keeps no record of is not missing in SaFE: one of a
// workload not dispatched yet, and an earlier RayJob head or submitter pod
// whose slot holds the record of its successor. A RayJob worker pod without
// a record is still missing.
func TestExternalReconcileSkipsPodsWithoutRecordKept(t *testing.T) {
	const cluster = "cluster-norecord"
	pending := clusterWorkload("workload-pending", cluster, "team-a")
	delete(pending.Annotations, v1.WorkloadDispatchedAnnotation)
	ray := clusterWorkload("workload-ray", cluster, "team-a",
		v1.WorkloadPod{PodId: "ray-head-new", PodUid: "ray-head-new-uid", Phase: corev1.PodRunning},
		v1.WorkloadPod{PodId: "ray-submit-new", PodUid: "ray-submit-new-uid", Phase: corev1.PodRunning})
	ray.Spec.GroupVersionKind.Kind = common.RayJobKind
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), pending, ray},
		dataPod("pod-early", "team-a", "workload-pending", corev1.PodPending),
		dataPod("ray-head-new", "team-a", "workload-ray", corev1.PodRunning),
		dataPod("ray-head-old", "team-a", "workload-ray", corev1.PodFailed),
		dataPod("ray-submit-new", "team-a", "workload-ray", corev1.PodRunning),
		dataPod("ray-submit-old", "team-a", "workload-ray", corev1.PodFailed),
		dataPod("ray-worker-group-a", "team-a", "workload-ray", corev1.PodRunning),
	)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalPodStateMismatch, cluster, "team-a", jmmetrics.MismatchMissingInSafe), 1.0)
}

// A forbidden optional list does not stop the pass: it is taken as empty and
// reported unavailable. Any other error of it still fails the pass, which is
// counted by stage and reason.
func TestExternalReconcileOptionalListForbidden(t *testing.T) {
	const cluster = "cluster-forbidden"
	jmmetrics.DeleteExternalReconcileSeries(cluster)
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning, withGPU(8)),
	)
	forbidden := func(resource string) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("denied"))
	}
	env.cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden("nodes")
	})
	env.prErr = forbidden("provisioningrequests")
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))
	assert.Equal(t, gaugeValue(jmmetrics.ExternalBudgetGPU, cluster, "team-a", jmmetrics.BudgetWaiting), 8.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileListUnavailable, cluster, jmmetrics.ListNodes), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileListUnavailable, cluster, jmmetrics.ListProvisioningRequests), 1.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileListUnavailable, cluster, jmmetrics.ListPodTemplates), 0.0)

	// An API the cluster does not serve is no objects, not unavailable.
	env.prErr = apierrors.NewNotFound(schema.GroupResource{Resource: "provisioningrequests"}, "")
	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(env.now.Unix()))
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileListUnavailable, cluster, jmmetrics.ListProvisioningRequests), 0.0)

	env.prErr = errors.New("connection refused")
	env.now = reconcileT0.Add(2 * time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Add(time.Minute).Unix()))
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalReconcileFailuresTotal.WithLabelValues(
		cluster, jmmetrics.StageDataplane, jmmetrics.ReasonError)), 1.0)
}

// The lists and the reads of the workload records each have a budget of
// their own: a pass whose two stages each take most of a budget publishes. A
// stage that runs out of its budget is counted as a timeout of that stage.
func TestExternalReconcileStagesHaveTheirOwnBudget(t *testing.T) {
	const cluster = "cluster-budget"
	jmmetrics.DeleteExternalReconcileSeries(cluster)
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{clusterWorkspace("team-a", cluster, true), live},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning),
	)
	const budget, stage = 400 * time.Millisecond, 250 * time.Millisecond
	env.e.listTimeout, env.e.recordsTimeout = budget, budget
	env.cs.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		time.Sleep(stage)
		return false, nil, nil
	})
	recordsDelay := stage
	env.e.r.Client = interceptor.NewClient(env.admin.(ctrlclient.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			if _, ok := list.(*v1.WorkloadList); ok {
				select {
				case <-time.After(recordsDelay):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return c.List(ctx, list, opts...)
		},
	})
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))

	recordsDelay = 2 * budget
	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalReconcileFailuresTotal.WithLabelValues(
		cluster, jmmetrics.StageRecords, jmmetrics.ReasonTimeout)), 1.0)
	assert.Equal(t, testutil.ToFloat64(jmmetrics.ExternalReconcileFailuresTotal.WithLabelValues(
		cluster, jmmetrics.StageDataplane, jmmetrics.ReasonTimeout)), 0.0)
}

// Only the pods of the external workspaces are kept, and only their workloads
// are read; a workload pod of another workspace still keeps its node busy.
func TestExternalReconcileKeepsOnlyExternalPods(t *testing.T) {
	const cluster = "cluster-mixed"
	live := clusterWorkload("workload-live", cluster, "team-a",
		v1.WorkloadPod{PodId: "pod-1", PodUid: "pod-1-uid", Phase: corev1.PodRunning})
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{
			clusterWorkspace("team-a", cluster, true), clusterWorkspace("team-b", cluster, false), live,
			clusterWorkload("workload-b", cluster, "team-b"),
		},
		dataPod("pod-1", "team-a", "workload-live", corev1.PodRunning),
		dataPod("pod-b", "team-b", "workload-b", corev1.PodRunning, onNode("vk-node-1")),
		virtualNode("vk-node-1", "team-a", reconcileT0.Add(-time.Hour)),
	)
	objs, err := env.e.listDataPlane(context.Background(), mustClientSets(t, env, cluster),
		map[string]struct{}{"team-a": {}})
	assert.NilError(t, err)
	assert.Equal(t, len(objs.pods), 1)
	assert.Equal(t, objs.pods[0].Name, "pod-1")

	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-a"), 0.0)
}

func mustClientSets(t *testing.T, env *reconcileEnv, cluster string) *ClusterClientSets {
	t.Helper()
	clientSets, err := GetClusterClientSets(env.e.r.clusterClientSets, cluster)
	assert.NilError(t, err)
	return clientSets
}

// leasedNode is a virtual node of workspace with the given lease labels.
func leasedNode(name, workspace string, labels map[string]string) *corev1.Node {
	n := virtualNode(name, workspace, reconcileT0.Add(-time.Hour))
	for k, v := range labels {
		n.Labels[k] = v
	}
	return n
}

func leaseAt(d time.Duration) string {
	return strconv.FormatInt(reconcileT0.Add(d).Unix(), 10)
}

// timedWorkload is a workload whose timeout counts from started; a zero
// timeout is none, and a zero started is no start time.
func timedWorkload(name, cluster string, timeout time.Duration, started time.Time) *v1.Workload {
	w := clusterWorkload(name, cluster, "team-a")
	if timeout > 0 {
		seconds := int(timeout.Seconds())
		w.Spec.Timeout = &seconds
	}
	if !started.IsZero() {
		w.Status.StartTime = &metav1.Time{Time: started}
	}
	return w
}

func withDispatchCount(n int, w *v1.Workload) *v1.Workload {
	v1.SetLabel(w, v1.WorkloadDispatchCntLabel, strconv.Itoa(n))
	return w
}

func ofDispatch(n int) podOpt {
	return func(p *corev1.Pod) { p.Labels[v1.WorkloadDispatchCntLabel] = strconv.Itoa(n) }
}

func queued(w *v1.Workload) *v1.Workload {
	delete(w.Annotations, v1.WorkloadDispatchedAnnotation)
	w.Status.Phase = v1.WorkloadPending
	return w
}

// A dispatched workload counts as short of lease when its timeout ends after
// the earliest lease of the nodes its pods run on. A workload counts as waiting
// while its timeout runs when it is back in the queue, or dispatched with no
// unfinished pod on a node: a pod waits for one, or there is no pod yet. Pods
// of an earlier dispatch are not taken into account. A workload without a
// timeout, or whose timeout has not started, counts in neither; a node with no
// lease, or one that does not parse, gives none; nor does a workload whose
// timeout has already passed.
func TestExternalReconcileWorkloadTimeouts(t *testing.T) {
	const cluster = "cluster-timeout"
	jmmetrics.DeleteExternalReconcileSeries(cluster)
	started := reconcileT0.Add(-time.Hour)
	const timeout = 2 * time.Hour // ends an hour after reconcileT0
	env := newReconcileEnv(t, cluster,
		[]ctrlclient.Object{
			clusterWorkspace("team-a", cluster, true),
			timedWorkload("w-short", cluster, timeout, started),
			timedWorkload("w-long", cluster, timeout, started),
			timedWorkload("w-no-timeout", cluster, 0, started),
			timedWorkload("w-legacy", cluster, timeout, started),
			timedWorkload("w-unparsable", cluster, timeout, started),
			timedWorkload("w-unlabelled", cluster, timeout, started),
			timedWorkload("w-several", cluster, timeout, started),
			timedWorkload("w-several-b", cluster, timeout, started),
			queued(timedWorkload("w-requeued", cluster, timeout, started)),
			queued(timedWorkload("w-queued-first", cluster, timeout, time.Time{})),
			timedWorkload("w-no-node", cluster, timeout, started),
			timedWorkload("w-no-node-no-timeout", cluster, 0, started),
			timedWorkload("w-no-node-not-started", cluster, timeout, time.Time{}),
			timedWorkload("w-partial", cluster, timeout, started),
			timedWorkload("w-no-pod", cluster, timeout, started),
			timedWorkload("w-deleting-only", cluster, timeout, started),
			timedWorkload("w-finished", cluster, timeout, started),
			queued(timedWorkload("w-requeued-stale", cluster, timeout, started)),
			withDispatchCount(2, timedWorkload("w-redispatched", cluster, timeout, started)),
			withDispatchCount(1, timedWorkload("w-dispatching", cluster, timeout, started)),
			queued(timedWorkload("w-elapsed-queued", cluster, timeout, reconcileT0.Add(-3*time.Hour))),
			timedWorkload("w-elapsed-on-node", cluster, timeout, reconcileT0.Add(-3*time.Hour)),
		},
		leasedNode("vk-short", "team-a", map[string]string{v1.ExternalLeaseEndLabel: leaseAt(10 * time.Minute)}),
		leasedNode("vk-long", "team-a", map[string]string{v1.ExternalLeaseEndLabel: leaseAt(10 * time.Hour)}),
		leasedNode("vk-legacy", "team-a", map[string]string{v1.ExternalLeaseEndLabelLegacy: leaseAt(10 * time.Minute)}),
		leasedNode("vk-both", "team-a", map[string]string{
			v1.ExternalLeaseEndLabel: leaseAt(10 * time.Hour), v1.ExternalLeaseEndLabelLegacy: leaseAt(10 * time.Minute)}),
		leasedNode("vk-unparsable", "team-a", map[string]string{v1.ExternalLeaseEndLabel: "soon"}),
		leasedNode("vk-unlabelled", "team-a", nil),
		leasedNode("vk-expired", "team-a", map[string]string{v1.ExternalLeaseEndLabel: leaseAt(-2 * time.Hour)}),
		dataPod("pod-short", "team-a", "w-short", corev1.PodRunning, onNode("vk-short")),
		dataPod("pod-long", "team-a", "w-long", corev1.PodRunning, onNode("vk-both")),
		dataPod("pod-no-timeout", "team-a", "w-no-timeout", corev1.PodRunning, onNode("vk-short")),
		dataPod("pod-legacy", "team-a", "w-legacy", corev1.PodRunning, onNode("vk-legacy")),
		dataPod("pod-unparsable", "team-a", "w-unparsable", corev1.PodRunning, onNode("vk-unparsable")),
		dataPod("pod-unlabelled", "team-a", "w-unlabelled", corev1.PodRunning, onNode("vk-unlabelled")),
		dataPod("pod-several-0", "team-a", "w-several", corev1.PodRunning, onNode("vk-long")),
		dataPod("pod-several-1", "team-a", "w-several", corev1.PodRunning, onNode("vk-short")),
		dataPod("pod-several-b-0", "team-a", "w-several-b", corev1.PodRunning, onNode("vk-short")),
		dataPod("pod-several-b-1", "team-a", "w-several-b", corev1.PodRunning, onNode("vk-long")),
		dataPod("pod-no-node", "team-a", "w-no-node", corev1.PodPending),
		dataPod("pod-no-node-no-timeout", "team-a", "w-no-node-no-timeout", corev1.PodPending),
		dataPod("pod-no-node-not-started", "team-a", "w-no-node-not-started", corev1.PodPending),
		dataPod("pod-partial-0", "team-a", "w-partial", corev1.PodRunning, onNode("vk-long")),
		dataPod("pod-partial-1", "team-a", "w-partial", corev1.PodPending),
		dataPod("pod-deleting-only", "team-a", "w-deleting-only", corev1.PodRunning, onNode("vk-short"), deleting()),
		dataPod("pod-finished", "team-a", "w-finished", corev1.PodSucceeded, onNode("vk-short")),
		dataPod("pod-requeued-stale", "team-a", "w-requeued-stale", corev1.PodRunning, onNode("vk-short")),
		dataPod("pod-redispatched-old", "team-a", "w-redispatched", corev1.PodRunning, onNode("vk-short"), ofDispatch(1)),
		dataPod("pod-dispatching", "team-a", "w-dispatching", corev1.PodRunning, onNode("vk-short"), ofDispatch(2)),
		dataPod("pod-elapsed-on-node", "team-a", "w-elapsed-on-node", corev1.PodRunning, onNode("vk-expired")),
	)
	shortfall := func() float64 {
		return gaugeValue(jmmetrics.ExternalWorkloadsLeaseShortfall, cluster, "team-a")
	}
	waiting := func() float64 {
		return gaugeValue(jmmetrics.ExternalWorkloadsTimeoutWhileWaiting, cluster, "team-a")
	}
	env.e.runOnce(context.Background())
	// w-short, w-legacy, and w-several and w-several-b, whose earliest lease
	// is vk-short's in either order; vk-both reads the current label. The pods
	// w-requeued-stale and w-redispatched left on vk-short are not where they
	// run; the pod of w-dispatching, made before its dispatch was counted, is.
	// w-elapsed-on-node and w-elapsed-queued are past their timeout.
	assert.Equal(t, shortfall(), 5.0)
	// w-requeued, w-requeued-stale, w-redispatched, w-no-node, w-no-pod and
	// w-deleting-only; w-partial runs on a node while another pod waits for one.
	assert.Equal(t, waiting(), 6.0)

	// A redispatch puts w-long back in the queue with its start time kept.
	ctx := context.Background()
	update := func(name string, change func(*v1.Workload)) {
		w := &v1.Workload{}
		assert.NilError(t, env.admin.Get(ctx, ctrlclient.ObjectKey{Name: name}, w))
		change(w)
		assert.NilError(t, env.admin.Update(ctx, w))
	}
	update("w-long", func(w *v1.Workload) { queued(w) })
	assert.NilError(t, env.cs.CoreV1().Pods("team-a").Delete(ctx, "pod-long", metav1.DeleteOptions{}))
	env.now = reconcileT0.Add(time.Minute)
	env.e.runOnce(ctx)
	assert.Equal(t, waiting(), 7.0)

	// Dispatched again, it waits before its new pod exists, and then while
	// that pod waits for a node.
	update("w-long", func(w *v1.Workload) {
		v1.SetAnnotation(w, v1.WorkloadDispatchedAnnotation, reconcileT0.Format(time.RFC3339))
	})
	env.now = reconcileT0.Add(90 * time.Second)
	env.e.runOnce(ctx)
	assert.Equal(t, waiting(), 7.0)
	_, err := env.cs.CoreV1().Pods("team-a").Create(ctx,
		dataPod("pod-long-2", "team-a", "w-long", corev1.PodPending), metav1.CreateOptions{})
	assert.NilError(t, err)
	env.now = reconcileT0.Add(2 * time.Minute)
	env.e.runOnce(ctx)
	assert.Equal(t, waiting(), 7.0)
	assert.Equal(t, shortfall(), 5.0)

	// Bound to a node whose lease ends first, it runs short of lease.
	pod, err := env.cs.CoreV1().Pods("team-a").Get(ctx, "pod-long-2", metav1.GetOptions{})
	assert.NilError(t, err)
	pod.Spec.NodeName, pod.Status.Phase = "vk-short", corev1.PodRunning
	_, err = env.cs.CoreV1().Pods("team-a").Update(ctx, pod, metav1.UpdateOptions{})
	assert.NilError(t, err)
	env.now = reconcileT0.Add(3 * time.Minute)
	env.e.runOnce(ctx)
	assert.Equal(t, waiting(), 6.0)
	assert.Equal(t, shortfall(), 6.0)

	// A failed pass keeps the last values of both, though w-short and
	// w-partial lose their pods on a node.
	for _, name := range []string{"pod-short", "pod-partial-0"} {
		assert.NilError(t, env.cs.CoreV1().Pods("team-a").Delete(ctx, name, metav1.DeleteOptions{}))
	}
	env.prErr = errors.New("connection refused")
	env.now = reconcileT0.Add(4 * time.Minute)
	env.e.runOnce(ctx)
	assert.Equal(t, shortfall(), 6.0)
	assert.Equal(t, waiting(), 6.0)

	env.prErr = nil
	env.now = reconcileT0.Add(5 * time.Minute)
	env.e.runOnce(ctx)
	assert.Equal(t, shortfall(), 5.0)
	assert.Equal(t, waiting(), 8.0)
}

// A workspace that is no longer external takes its series with it, and so
// does a cluster that no longer hosts an external workspace or is removed.
func TestExternalReconcileRemovesSeries(t *testing.T) {
	const cluster = "cluster-rm"
	env := newReconcileEnv(t, cluster, []ctrlclient.Object{
		clusterWorkspace("team-a", cluster, true), clusterWorkspace("team-c", cluster, true),
	})
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalIdleNodes, cluster, "team-c"), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalWorkloadsLeaseShortfall, cluster, "team-c"), 0.0)
	assert.Equal(t, gaugeValue(jmmetrics.ExternalWorkloadsTimeoutWhileWaiting, cluster, "team-c"), 0.0)

	teamC := &v1.Workspace{}
	assert.NilError(t, env.admin.Get(context.Background(), ctrlclient.ObjectKey{Name: "team-c"}, teamC))
	teamC.Labels = nil
	assert.NilError(t, env.admin.Update(context.Background(), teamC))
	env.e.runOnce(context.Background())
	assert.Equal(t, dropSeries(jmmetrics.ExternalIdleNodes, prometheus.Labels{"cluster": cluster, "workspace": "team-c"}), 0)
	assert.Equal(t, dropSeries(jmmetrics.ExternalPodStateMismatch, prometheus.Labels{"cluster": cluster, "workspace": "team-c"}), 0)
	assert.Equal(t, dropSeries(jmmetrics.ExternalWorkloadsLeaseShortfall, prometheus.Labels{"cluster": cluster, "workspace": "team-c"}), 0)
	assert.Equal(t, dropSeries(jmmetrics.ExternalWorkloadsTimeoutWhileWaiting, prometheus.Labels{"cluster": cluster, "workspace": "team-c"}), 0)

	teamA := &v1.Workspace{}
	assert.NilError(t, env.admin.Get(context.Background(), ctrlclient.ObjectKey{Name: "team-a"}, teamA))
	assert.NilError(t, env.admin.Delete(context.Background(), teamA))
	env.e.runOnce(context.Background())
	for _, v := range []seriesVec{jmmetrics.ExternalReconcileLastSuccess, jmmetrics.ExternalDataplanePods,
		jmmetrics.ExternalPodStateMismatch, jmmetrics.ExternalOrphans, jmmetrics.ExternalBudgetGPU,
		jmmetrics.ExternalIdleNodes, jmmetrics.ExternalNodeIdleOldestSeconds,
		jmmetrics.ExternalWorkloadsLeaseShortfall, jmmetrics.ExternalWorkloadsTimeoutWhileWaiting} {
		assert.Equal(t, dropSeries(v, prometheus.Labels{"cluster": cluster}), 0)
	}
	assert.Equal(t, len(env.e.clusters), 0)
}

// A cluster removed while a pass reads it gets no series from that pass.
func TestExternalReconcileSkipsClusterRemovedDuringPass(t *testing.T) {
	const cluster = "cluster-removed-mid-pass"
	env := newReconcileEnv(t, cluster, []ctrlclient.Object{clusterWorkspace("team-a", cluster, true)})
	env.e.listProvisioningRequests = func(context.Context, *ClusterClientSets) ([]objectRef, error) {
		env.e.r.deleteClusterClientSet(cluster)
		return nil, nil
	}
	env.e.runOnce(context.Background())
	for _, v := range []seriesVec{jmmetrics.ExternalReconcileLastSuccess, jmmetrics.ExternalDataplanePods,
		jmmetrics.ExternalPodStateMismatch, jmmetrics.ExternalOrphans, jmmetrics.ExternalBudgetGPU,
		jmmetrics.ExternalIdleNodes, jmmetrics.ExternalNodeIdleOldestSeconds} {
		assert.Equal(t, dropSeries(v, prometheus.Labels{"cluster": cluster}), 0)
	}
	env.e.runOnce(context.Background())
	assert.Equal(t, len(env.e.clusters), 0)
}

func TestExternalReconcileForgetsClusterWithoutClient(t *testing.T) {
	const cluster = "cluster-gone-client"
	env := newReconcileEnv(t, cluster, []ctrlclient.Object{clusterWorkspace("team-a", cluster, true)})
	env.e.runOnce(context.Background())
	assert.Equal(t, gaugeValue(jmmetrics.ExternalReconcileLastSuccess, cluster), float64(reconcileT0.Unix()))

	env.e.r.deleteClusterClientSet(cluster)
	assert.Equal(t, dropSeries(jmmetrics.ExternalReconcileLastSuccess, prometheus.Labels{"cluster": cluster}), 0)
	env.e.runOnce(context.Background())
	assert.Equal(t, dropSeries(jmmetrics.ExternalReconcileLastSuccess, prometheus.Labels{"cluster": cluster}), 0)
	assert.Equal(t, len(env.e.clusters), 0)
}

func TestPodGPURequest(t *testing.T) {
	gpus := func(n int64) corev1.ResourceList {
		return corev1.ResourceList{common.AmdGpu: *resource.NewQuantity(n, resource.DecimalSI)}
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Containers: []corev1.Container{
			{Resources: corev1.ResourceRequirements{Requests: gpus(2)}},
			{Resources: corev1.ResourceRequirements{Limits: gpus(1)}},
		},
	}}
	assert.Equal(t, podGPURequest(pod), int64(3))
	pod.Spec.InitContainers = []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: gpus(8)}}}
	assert.Equal(t, podGPURequest(pod), int64(8))
	assert.Equal(t, podGPURequest(&corev1.Pod{}), int64(0))
}

func TestPodGPURequestSidecarsAndMixedResources(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	req := func(name corev1.ResourceName, n int64) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{name: *resource.NewQuantity(n, resource.DecimalSI)}}
	}
	// A restartable init container runs beside the app containers.
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{RestartPolicy: &always, Resources: req(common.AmdGpu, 1)}},
		Containers:     []corev1.Container{{Resources: req(common.AmdGpu, 2)}},
	}}
	assert.Equal(t, podGPURequest(pod), int64(3))
	// An init container after a sidecar runs with it: 1 + 4 while it runs.
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{Resources: req(common.AmdGpu, 4)})
	assert.Equal(t, podGPURequest(pod), int64(5))
	// Init and app containers asking for different GPU resources hold both.
	pod = &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Resources: req(common.NvidiaGpu, 4)}},
		Containers:     []corev1.Container{{Resources: req(common.AmdGpu, 2)}},
	}}
	assert.Equal(t, podGPURequest(pod), int64(6))
}

func TestPodPhaseLabel(t *testing.T) {
	assert.Equal(t, jmmetrics.PodPhaseLabel("Running"), "Running")
	assert.Equal(t, jmmetrics.PodPhaseLabel(""), "Unknown")
	assert.Equal(t, jmmetrics.PodPhaseLabel("Terminating"), "Unknown")
}

func TestListPagesFollowsContinue(t *testing.T) {
	var calls []metav1.ListOptions
	err := listPages("a=b", func(opts metav1.ListOptions) (string, error) {
		calls = append(calls, opts)
		if len(calls) < 3 {
			return "next", nil
		}
		return "", nil
	})
	assert.NilError(t, err)
	assert.Equal(t, len(calls), 3)
	assert.Equal(t, calls[0].Continue, "")
	assert.Equal(t, calls[2].Continue, "next")
	assert.Equal(t, calls[0].Limit, int64(externalListPageSize))
	assert.Equal(t, calls[0].LabelSelector, "a=b")
}

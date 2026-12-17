/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/viper"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonquantity "github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

const (
	gpuResource = corev1.ResourceName(common.AmdGpu)
	gpuQuota    = corev1.ResourceName("requests." + common.AmdGpu)
)

func qty(list corev1.ResourceList, name corev1.ResourceName) string {
	q := list[name]
	return q.String()
}

func budgetQuota(namespace string, hard, used corev1.ResourceList) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: v1.ExternalBudgetQuotaName, Namespace: namespace},
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
		Status:     corev1.ResourceQuotaStatus{Hard: hard, Used: used},
	}
}

func externalWorkspace(cluster, nodeFlavor string, replica int) *v1.Workspace {
	workspace := genMockWorkspace(cluster, nodeFlavor, replica)
	workspace.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
	return workspace
}

// newExternalReconciler wires a reconciler whose data plane for cluster is dataPlane. Each
// test uses its own cluster name: the client manager is a process-wide singleton.
func newExternalReconciler(t *testing.T, cluster string, dataPlane *k8sfake.Clientset,
	objs ...client.Object) (*WorkspaceReconciler, client.Client, *record.FakeRecorder) {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...)
	for _, o := range objs {
		if w, ok := o.(*v1.Workspace); ok {
			builder = builder.WithStatusSubresource(w)
		}
	}
	cli := builder.Build()
	r := newMockWorkspaceReconciler(cli)
	recorder := record.NewFakeRecorder(10)
	r.recorder = recorder
	r.clientManager.AddOrReplace(cluster, commonclient.NewClientFactoryWithOnlyClient(
		context.Background(), cluster, dataPlane))
	t.Cleanup(func() { _ = r.clientManager.Delete(cluster) })
	return &r, cli, recorder
}

// The quota name is a contract with the capacity supplier, which knows namespaces but not
// workspaces. Pinned as a literal so a rename of the constant cannot pass unnoticed.
func TestExternalBudgetQuotaName(t *testing.T) {
	assert.Equal(t, v1.ExternalBudgetQuotaName, "external-budget")
}

func TestIsExternalWorkspace(t *testing.T) {
	workspace := genMockWorkspace("c", "f", 0)
	assert.Equal(t, v1.IsExternalWorkspace(workspace), false)
	workspace.Labels[v1.WorkspaceExternalLabel] = "yes"
	assert.Equal(t, v1.IsExternalWorkspace(workspace), false)
	workspace.Labels[v1.WorkspaceExternalLabel] = v1.TrueStr
	assert.Equal(t, v1.IsExternalWorkspace(workspace), true)
}

func TestQuotaHardToResources(t *testing.T) {
	got := quotaHardToResources(corev1.ResourceList{
		gpuQuota:                               resource.MustParse("16"),
		"requests.cpu":                         resource.MustParse("200"),
		corev1.ResourceCPU:                     resource.MustParse("100"), // smaller: the one enforced
		corev1.ResourceMemory:                  resource.MustParse("2Ti"),
		"requests.memory":                      resource.MustParse("3Ti"),
		"requests.ephemeral-storage":           resource.MustParse("8Ti"),
		"limits.cpu":                           resource.MustParse("1"),
		corev1.ResourcePods:                    resource.MustParse("10"),
		"count/deployments.apps":               resource.MustParse("1"),
		corev1.ResourceName("requests.rdma/x"): resource.MustParse("2"),
	})
	want := corev1.ResourceList{
		gpuResource:                     resource.MustParse("16"),
		corev1.ResourceCPU:              resource.MustParse("100"),
		corev1.ResourceMemory:           resource.MustParse("2Ti"),
		corev1.ResourceEphemeralStorage: resource.MustParse("8Ti"),
		"rdma/x":                        resource.MustParse("2"),
	}
	assert.Assert(t, commonquantity.Equal(got, want), "got %v, want %v", got, want)
}

// The budget is spec.hard for both totals. status.used is deliberately not subtracted: the
// job-manager queue subtracts every dispatched workload from AvailableResources itself, so
// subtracting used here would count a running workload twice.
func TestSyncExternalWorkspaceWritesQuotaHard(t *testing.T) {
	const cluster = "ext-budget-hard"
	workspace := externalWorkspace(cluster, "flavor", 0)
	workspace.Status.AvailableReplica = 2
	hard := corev1.ResourceList{
		gpuQuota:                     resource.MustParse("16"),
		"requests.cpu":               resource.MustParse("256"),
		"requests.memory":            resource.MustParse("4Ti"),
		"requests.ephemeral-storage": resource.MustParse("10Ti"),
	}
	used := corev1.ResourceList{gpuQuota: resource.MustParse("8")}
	dataPlane := k8sfake.NewClientset(budgetQuota(workspace.Name, hard, used))
	r, cli, recorder := newExternalReconciler(t, cluster, dataPlane, workspace)

	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))

	stored := storedWorkspace(t, cli, workspace.Name)
	want := quotaHardToResources(hard)
	assert.Equal(t, qty(stored.Status.TotalResources, gpuResource), "16")
	assert.Assert(t, commonquantity.Equal(stored.Status.TotalResources, want))
	assert.Assert(t, commonquantity.Equal(stored.Status.AvailableResources, want))
	assert.Equal(t, len(stored.Status.AbnormalResources), 0)
	assert.Equal(t, stored.Status.AvailableReplica, 0)
	assert.Equal(t, len(recorder.Events), 0)
}

// Raising the quota is picked up by the next sync, with no restart.
func TestSyncExternalWorkspaceFollowsQuotaChange(t *testing.T) {
	const cluster = "ext-budget-change"
	workspace := externalWorkspace(cluster, "flavor", 0)
	dataPlane := k8sfake.NewClientset(budgetQuota(workspace.Name,
		corev1.ResourceList{gpuQuota: resource.MustParse("16")}, nil))
	r, cli, _ := newExternalReconciler(t, cluster, dataPlane, workspace)
	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))

	_, err := dataPlane.CoreV1().ResourceQuotas(workspace.Name).Update(context.Background(),
		budgetQuota(workspace.Name, corev1.ResourceList{gpuQuota: resource.MustParse("24")}, nil),
		metav1.UpdateOptions{})
	assert.NilError(t, err)
	workspace = storedWorkspace(t, cli, workspace.Name)
	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))

	stored := storedWorkspace(t, cli, workspace.Name)
	assert.Equal(t, qty(stored.Status.AvailableResources, gpuResource), "24")
	assert.Equal(t, qty(stored.Status.TotalResources, gpuResource), "24")
}

// No quota means no budget: the previous totals are cleared, not kept, and the workspace
// carries an event saying which quota is missing.
func TestSyncExternalWorkspaceWithoutQuotaIsZero(t *testing.T) {
	const cluster = "ext-budget-missing"
	workspace := externalWorkspace(cluster, "flavor", 0)
	workspace.Status.TotalResources = corev1.ResourceList{gpuResource: resource.MustParse("16")}
	workspace.Status.AvailableResources = corev1.ResourceList{gpuResource: resource.MustParse("16")}
	r, cli, recorder := newExternalReconciler(t, cluster, k8sfake.NewClientset(), workspace)

	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))

	stored := storedWorkspace(t, cli, workspace.Name)
	assert.Equal(t, len(stored.Status.TotalResources), 0)
	assert.Equal(t, len(stored.Status.AvailableResources), 0)
	assert.Equal(t, len(recorder.Events), 1)
	event := <-recorder.Events
	assert.Assert(t, strings.Contains(event, ExternalBudgetMissingReason), event)
	assert.Assert(t, strings.Contains(event, v1.ExternalBudgetQuotaName), event)
	assert.Assert(t, strings.Contains(event, workspace.Name), event)
}

// missingQuotaWarnings captures the klog output through a logger and returns a function that
// counts the reports so far about a missing budget quota. The repeat level (V(4)) is off by
// default, so only first-time reports are counted.
func missingQuotaWarnings(t *testing.T) func() int {
	t.Helper()
	var mu sync.Mutex
	count := 0
	klog.SetLogger(funcr.New(func(prefix, args string) {
		if strings.Contains(args, "no ResourceQuota") {
			mu.Lock()
			count++
			mu.Unlock()
		}
	}, funcr.Options{}))
	t.Cleanup(klog.ClearLogger)
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

// A missing quota is warned about once per absence while the event is emitted on every pass.
// When the quota comes back and goes away again, the next absence is warned about again.
func TestSyncExternalWorkspaceLogsMissingQuotaOncePerAbsence(t *testing.T) {
	const cluster = "ext-budget-log-once"
	workspace := externalWorkspace(cluster, "flavor", 0)
	dataPlane := k8sfake.NewClientset()
	r, cli, recorder := newExternalReconciler(t, cluster, dataPlane, workspace)
	t.Cleanup(func() { externalBudgetMissingLogged.Delete(workspace.Name) })
	warnings := missingQuotaWarnings(t)
	sync := func() {
		t.Helper()
		assert.NilError(t, r.syncWorkspace(context.Background(), storedWorkspace(t, cli, workspace.Name)))
	}

	sync()
	sync()
	assert.Equal(t, warnings(), 1)
	assert.Equal(t, len(recorder.Events), 2)

	quota := budgetQuota(workspace.Name, corev1.ResourceList{gpuQuota: resource.MustParse("8")}, nil)
	_, err := dataPlane.CoreV1().ResourceQuotas(workspace.Name).Create(context.Background(), quota, metav1.CreateOptions{})
	assert.NilError(t, err)
	sync()
	_, logged := externalBudgetMissingLogged.Load(workspace.Name)
	assert.Equal(t, logged, false)
	assert.Equal(t, len(recorder.Events), 2)

	assert.NilError(t, dataPlane.CoreV1().ResourceQuotas(workspace.Name).Delete(
		context.Background(), v1.ExternalBudgetQuotaName, metav1.DeleteOptions{}))
	sync()
	assert.Equal(t, warnings(), 2)
	assert.Equal(t, len(recorder.Events), 3)
}

// Forgetting a workspace resets its missing-quota state, so a workspace that is added again
// is warned about again.
func TestForgetExternalBudgetResetsMissingQuotaState(t *testing.T) {
	const name = "ext-budget-forget"
	externalBudgetMissingLogged.Store(name, struct{}{})
	forgetExternalBudget(name)
	_, logged := externalBudgetMissingLogged.Load(name)
	assert.Equal(t, logged, false)
}

// A quota that could not be read is not an absent one: the error comes back and the last
// known budget stays, instead of being zeroed by a transient failure.
func TestSyncExternalWorkspaceReadErrorKeepsStatus(t *testing.T) {
	const cluster = "ext-budget-forbidden"
	workspace := externalWorkspace(cluster, "flavor", 0)
	workspace.Status.TotalResources = corev1.ResourceList{gpuResource: resource.MustParse("16")}
	workspace.Status.AvailableResources = corev1.ResourceList{gpuResource: resource.MustParse("16")}
	dataPlane := k8sfake.NewClientset()
	dataPlane.PrependReactor("get", "resourcequotas",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Resource: "resourcequotas"}, v1.ExternalBudgetQuotaName, nil)
		})
	r, cli, recorder := newExternalReconciler(t, cluster, dataPlane, workspace)

	err := r.syncWorkspace(context.Background(), workspace)
	assert.Assert(t, apierrors.IsForbidden(err), "got %v", err)

	stored := storedWorkspace(t, cli, workspace.Name)
	assert.Equal(t, qty(stored.Status.TotalResources, gpuResource), "16")
	assert.Equal(t, qty(stored.Status.AvailableResources, gpuResource), "16")
	assert.Equal(t, len(recorder.Events), 0)
}

// An external workspace is not scaled by node: spec.Replica asks for a node and a free one of
// the right flavor is in the fleet, yet nothing is bound. The phase becomes Running and the
// reconcile comes back to re-read the quota.
func TestReconcileExternalWorkspaceSkipsScaling(t *testing.T) {
	const cluster = "ext-budget-noscale"
	nodeFlavor := genMockNodeFlavor()
	workspace := externalWorkspace(cluster, nodeFlavor.Name, 1)
	workspace.Status.Phase = v1.WorkspaceCreating
	free := genMockAdminNode("ext-free-node", cluster, nodeFlavor)
	dataPlane := k8sfake.NewClientset(budgetQuota(workspace.Name,
		corev1.ResourceList{gpuQuota: resource.MustParse("8")}, nil),
		genMockK8sNode(free.Name, cluster, nodeFlavor.Name, workspace.Name))
	r, cli, _ := newExternalReconciler(t, cluster, dataPlane, workspace, free, nodeFlavor)

	result, err := r.processWorkspace(context.Background(), workspace)
	assert.NilError(t, err)

	node := &v1.Node{}
	assert.NilError(t, cli.Get(context.Background(), client.ObjectKey{Name: free.Name}, node))
	assert.Equal(t, node.GetSpecWorkspace(), "")
	stored := storedWorkspace(t, cli, workspace.Name)
	assert.Equal(t, stored.Status.Phase, v1.WorkspaceRunning)
	assert.Equal(t, qty(stored.Status.TotalResources, gpuResource), "8")
	assert.Equal(t, result.RequeueAfter, externalBudgetResync())
}

// resync==0 means budget polling is disabled; keep the caller's RequeueAfter.
func TestFinishExternalWorkspacePreservesActionWhenResyncDisabled(t *testing.T) {
	viper.Set("external_execution.workspace_resync_seconds", 0)
	t.Cleanup(func() { viper.Set("external_execution.workspace_resync_seconds", 30) })

	workspace := externalWorkspace("ext-budget-noresync", "flavor", 1)
	workspace.Status.Phase = v1.WorkspaceRunning
	r := &WorkspaceReconciler{}
	want := 45 * time.Second
	got, err := r.finishExternalWorkspace(context.Background(), workspace,
		ctrlruntime.Result{RequeueAfter: want})
	assert.NilError(t, err)
	assert.Equal(t, got.RequeueAfter, want)
}

func budgetSeries(t *testing.T, cluster, workspace string) (hard float64, hasHard bool, syncedAt float64, hasSync bool) {
	t.Helper()
	hard, hasHard = seriesValue(t, rmmetrics.ExternalBudgetGPU,
		map[string]string{"cluster": cluster, "workspace": workspace, "state": rmmetrics.BudgetHard})
	syncedAt, hasSync = seriesValue(t, rmmetrics.ExternalBudgetSyncTimestamp,
		map[string]string{"cluster": cluster, "workspace": workspace})
	return
}

// The hard series is the GPU limit of the quota, and the sync time is when it was read.
func TestSyncExternalWorkspaceSetsBudgetMetrics(t *testing.T) {
	const cluster = "ext-budget-metrics"
	workspace := externalWorkspace(cluster, "flavor", 0)
	t.Cleanup(func() { rmmetrics.DeleteExternalBudgetSeries(workspace.Name) })
	dataPlane := k8sfake.NewClientset(budgetQuota(workspace.Name, corev1.ResourceList{
		gpuQuota:       resource.MustParse("16"),
		"requests.cpu": resource.MustParse("256"),
	}, nil))
	r, cli, _ := newExternalReconciler(t, cluster, dataPlane, workspace)

	before := time.Now().Unix()
	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))
	hard, hasHard, syncedAt, hasSync := budgetSeries(t, cluster, workspace.Name)
	assert.Assert(t, hasHard && hasSync)
	assert.Equal(t, hard, float64(16))
	assert.Assert(t, int64(syncedAt) >= before, "sync time %v before %v", syncedAt, before)

	_, err := dataPlane.CoreV1().ResourceQuotas(workspace.Name).Update(context.Background(),
		budgetQuota(workspace.Name, corev1.ResourceList{gpuQuota: resource.MustParse("8")}, nil),
		metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, r.syncWorkspace(context.Background(), storedWorkspace(t, cli, workspace.Name)))
	hard, _, _, _ = budgetSeries(t, cluster, workspace.Name)
	assert.Equal(t, hard, float64(8))
}

// A missing quota is a read that succeeded: the budget is zero and the sync time moves.
func TestSyncExternalWorkspaceWithoutQuotaSetsZeroBudget(t *testing.T) {
	const cluster = "ext-budget-metrics-missing"
	workspace := externalWorkspace(cluster, "flavor", 0)
	t.Cleanup(func() { rmmetrics.DeleteExternalBudgetSeries(workspace.Name) })
	rmmetrics.SetExternalBudget(cluster, workspace.Name, 16, time.Unix(1, 0))
	r, _, _ := newExternalReconciler(t, cluster, k8sfake.NewClientset(), workspace)

	assert.NilError(t, r.syncWorkspace(context.Background(), workspace))
	hard, hasHard, syncedAt, _ := budgetSeries(t, cluster, workspace.Name)
	assert.Assert(t, hasHard)
	assert.Equal(t, hard, float64(0))
	assert.Assert(t, syncedAt > 1)
}

// A quota that could not be read leaves both series as the last successful read set them.
func TestSyncExternalWorkspaceReadErrorKeepsBudgetMetrics(t *testing.T) {
	const cluster = "ext-budget-metrics-forbidden"
	workspace := externalWorkspace(cluster, "flavor", 0)
	t.Cleanup(func() { rmmetrics.DeleteExternalBudgetSeries(workspace.Name) })
	rmmetrics.SetExternalBudget(cluster, workspace.Name, 16, time.Unix(100, 0))
	dataPlane := k8sfake.NewClientset()
	dataPlane.PrependReactor("get", "resourcequotas",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Resource: "resourcequotas"}, v1.ExternalBudgetQuotaName, nil)
		})
	r, _, _ := newExternalReconciler(t, cluster, dataPlane, workspace)

	assert.Assert(t, r.syncWorkspace(context.Background(), workspace) != nil)
	hard, _, syncedAt, _ := budgetSeries(t, cluster, workspace.Name)
	assert.Equal(t, hard, float64(16))
	assert.Equal(t, syncedAt, float64(100))
}

func TestBudgetGPU(t *testing.T) {
	assert.Equal(t, budgetGPU(nil), int64(0))
	assert.Equal(t, budgetGPU(corev1.ResourceList{
		gpuResource:        resource.MustParse("8"),
		common.NvidiaGpu:   resource.MustParse("4"),
		corev1.ResourceCPU: resource.MustParse("64"),
	}), int64(12))
}

// A workspace that stops being external, and one that is deleted, take their budget series
// with them on the next reconcile.
func TestReconcileRemovesBudgetMetricsOfNonExternalWorkspace(t *testing.T) {
	const cluster = "ext-budget-metrics-gone"
	workspace := externalWorkspace(cluster, "flavor", 0)
	other := externalWorkspace(cluster, "flavor", 0)
	t.Cleanup(func() {
		rmmetrics.DeleteExternalBudgetSeries(workspace.Name)
		rmmetrics.DeleteExternalBudgetSeries(other.Name)
	})
	r, cli, _ := newExternalReconciler(t, cluster, k8sfake.NewClientset(), workspace)
	rmmetrics.SetExternalBudget(cluster, workspace.Name, 16, time.Now())
	rmmetrics.SetExternalBudget(cluster, other.Name, 8, time.Now())

	stored := storedWorkspace(t, cli, workspace.Name)
	delete(stored.Labels, v1.WorkspaceExternalLabel)
	assert.NilError(t, cli.Update(context.Background(), stored))
	_, _ = r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: workspace.Name}})
	_, hasHard, _, hasSync := budgetSeries(t, cluster, workspace.Name)
	assert.Assert(t, !hasHard && !hasSync)

	// other does not exist in the store: it was deleted.
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: other.Name}})
	assert.NilError(t, err)
	_, hasHard, _, hasSync = budgetSeries(t, cluster, other.Name)
	assert.Assert(t, !hasHard && !hasSync)
}

// A removed cluster takes the budget and node series of its workspaces with it.
func TestClusterRemovedDeletesExternalSeries(t *testing.T) {
	const cluster = "ext-budget-metrics-cluster"
	rmmetrics.SetExternalBudget(cluster, "team-a", 16, time.Now())
	rmmetrics.SetExternalNodes(cluster, "team-a", map[string]int{rmmetrics.ExternalNodeReady: 1})
	rmmetrics.SetExternalNodeCRMismatch(cluster, rmmetrics.MismatchVKWithoutCR, 0)
	rmmetrics.SetExternalBudget("ext-budget-metrics-kept", "team-a", 8, time.Now())
	t.Cleanup(func() { rmmetrics.DeleteClusterSeries("ext-budget-metrics-kept") })
	r := &ClusterReconciler{ClusterBaseReconciler: &ClusterBaseReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()}}

	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: cluster}})
	assert.NilError(t, err)

	for _, c := range []prometheus.Collector{rmmetrics.ExternalBudgetGPU, rmmetrics.ExternalBudgetSyncTimestamp,
		rmmetrics.ExternalNodes, rmmetrics.ExternalNodeCRMismatch} {
		assert.Equal(t, len(seriesOf(t, c, map[string]string{"cluster": cluster})), 0)
	}
	_, hasHard, _, _ := budgetSeries(t, "ext-budget-metrics-kept", "team-a")
	assert.Assert(t, hasHard)
}

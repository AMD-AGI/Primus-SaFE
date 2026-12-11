/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

// stageObservations returns how many times a stage was left, and the seconds spent.
func stageObservations(t *testing.T, cluster, workspace, stage string) (uint64, float64) {
	t.Helper()
	h := jmmetrics.ExternalStageSeconds.WithLabelValues(cluster, workspace, stage).(prometheus.Histogram)
	var pb dto.Metric
	if err := h.Write(&pb); err != nil {
		t.Fatal(err)
	}
	return pb.GetHistogram().GetSampleCount(), pb.GetHistogram().GetSampleSum()
}

func stageScheme() *runtime.Scheme {
	sch := runtime.NewScheme()
	_ = v1.AddToScheme(sch)
	return sch
}

func stageDynamic() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			podTemplateGVR:         "PodTemplateList",
			provisioningRequestGVR: "ProvisioningRequestList",
		})
}

func storedState(t *testing.T, cli client.Client, name string) *v1.WorkloadExternalExecution {
	t.Helper()
	stored := &v1.Workload{}
	if err := cli.Get(context.Background(), client.ObjectKey{Name: name}, stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.ExternalExecution == nil {
		return &v1.WorkloadExternalExecution{}
	}
	return stored.Status.ExternalExecution
}

// A single-pod workload leaves the queue for waiting_node when it is admitted; its
// first queue wait counts from its creation when it was not recorded.
func TestAdmitSingleLeavesQueueForWaitingNode(t *testing.T) {
	const cluster = "cluster-stage-single"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := gpuWorkload()
	w.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).Build()
	r := &SchedulerReconciler{Client: cli}

	ok, _, err := r.admitExternalViaScheduler(context.Background(), w, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: w.Spec.Workspace}})
	if err != nil || !ok {
		t.Fatalf("admit: ok=%v err=%v", ok, err)
	}
	state := storedState(t, cli, w.Name)
	if state.Stage != v1.ExternalStageWaitingNode || state.StageSince == nil {
		t.Fatalf("stage = %+v, want waiting_node", state)
	}
	n, sum := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageQueued)
	if n != 1 || sum < 3500 {
		t.Fatalf("queued observations = %d (%vs), want one of about an hour", n, sum)
	}

	// A second pass of the same generation changes nothing.
	ok, _, err = r.admitExternalViaScheduler(context.Background(), w, &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: w.Spec.Workspace}})
	if err != nil || !ok {
		t.Fatalf("second admit: ok=%v err=%v", ok, err)
	}
	if n, _ := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageQueued); n != 1 {
		t.Fatalf("queued observed %d times, want 1", n)
	}
}

// A redispatch starts a new generation: the stage of the earlier one is left and the
// workload starts again.
func TestAdmitRedispatchStartsAgain(t *testing.T) {
	const cluster = "cluster-stage-redispatch"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := gpuWorkload()
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	v1.SetLabel(w, v1.WorkloadDispatchCntLabel, "1")
	since := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode:      v1.ExternalPlacementKubeScheduler,
		DispatchGeneration: 1,
		Stage:              v1.ExternalStageQueued,
		StageSince:         &since,
	}
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).Build()
	r := &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: stageDynamic()}

	if _, err := r.ensureExternalSchedulerState(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	state := storedState(t, cli, w.Name)
	if state.DispatchGeneration != 2 || state.Stage != v1.ExternalStageWaitingNode {
		t.Fatalf("state = %+v, want generation 2 in waiting_node", state)
	}
	if n, sum := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageQueued); n != 1 || sum < 590 {
		t.Fatalf("queued observations = %d (%vs), want one of about ten minutes", n, sum)
	}
}

func setPRConditions(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns, name string, conditions ...map[string]interface{}) {
	t.Helper()
	got, err := dyn.Resource(provisioningRequestGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		items = append(items, c)
	}
	_ = unstructured.SetNestedSlice(got.Object, items, "status", "conditions")
	if _, err = dyn.Resource(provisioningRequestGVR).Namespace(ns).Update(context.Background(), got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

type stageGang struct {
	w   *v1.Workload
	ws  *v1.Workspace
	cli client.Client
	dyn *dynamicfake.FakeDynamicClient
	r   *SchedulerReconciler
}

func newStageGang(t *testing.T, cluster string, funcs ...interceptor.Funcs) *stageGang {
	w := gangWorkload()
	w.UID = types.UID("gang-" + cluster)
	w.Spec.Workspace = "team-a"
	w.Spec.Images = []string{"registry.example.invalid/app:v1"}
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	builder := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w)
	if len(funcs) > 0 {
		builder = builder.WithInterceptorFuncs(funcs[0])
	}
	cli := builder.Build()
	dyn := stageDynamic()
	return &stageGang{w: w, ws: &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}, cli: cli, dyn: dyn,
		r: &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: dyn}}
}

// admit runs one admission pass on the stored workload and returns the stored state.
func (g *stageGang) admit(t *testing.T) (bool, *v1.WorkloadExternalExecution) {
	t.Helper()
	stored := &v1.Workload{}
	if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, stored); err != nil {
		t.Fatal(err)
	}
	ok, _, err := g.r.admitExternalViaScheduler(context.Background(), stored, g.ws)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	return ok, storedState(t, g.cli, g.w.Name)
}

func provisioned(cluster, result string) float64 {
	return testutil.ToFloat64(jmmetrics.ExternalProvisioningTotal.WithLabelValues(cluster, "team-a", result))
}

// A gang is provisioning while its request is not provisioned, carries the request's
// waiting reason, and moves to waiting_node once it is; the outcome counts once.
func TestGangProvisioningStageAndOutcomeCountedOnce(t *testing.T) {
	const cluster = "cluster-stage-gang"
	defer jmmetrics.DeleteClusterSeries(cluster)
	g := newStageGang(t, cluster)

	ok, state := g.admit(t)
	if ok || state.Stage != v1.ExternalStageProvisioning || state.StageReason != "" {
		t.Fatalf("first pass: ok=%v state=%+v, want provisioning", ok, state)
	}
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Provisioned", "status": "False", "reason": "CapacityUnavailable"})
	ok, state = g.admit(t)
	if ok || state.Stage != v1.ExternalStageProvisioning || state.StageReason != "CapacityUnavailable" {
		t.Fatalf("waiting pass: ok=%v state=%+v, want provisioning/CapacityUnavailable", ok, state)
	}
	if n, _ := stageObservations(t, cluster, "team-a", v1.ExternalStageProvisioning); n != 0 {
		t.Fatalf("a reason change observed the stage")
	}

	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Provisioned", "status": "True", "reason": "Provisioned"})
	for i := 0; i < 2; i++ {
		ok, state = g.admit(t)
		if !ok || state.Stage != v1.ExternalStageWaitingNode || state.StageReason != "" {
			t.Fatalf("pass %d after Provisioned: ok=%v state=%+v", i, ok, state)
		}
	}
	if got := provisioned(cluster, jmmetrics.ProvisioningProvisioned); got != 1 {
		t.Fatalf("provisioned = %v, want 1", got)
	}
	if n, _ := stageObservations(t, cluster, "team-a", v1.ExternalStageProvisioning); n != 1 {
		t.Fatalf("provisioning observed %d times, want 1", n)
	}
}

func TestGangFailedOutcomeCountedOnce(t *testing.T) {
	const cluster = "cluster-stage-failed"
	defer jmmetrics.DeleteClusterSeries(cluster)
	g := newStageGang(t, cluster)
	_, state := g.admit(t)
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Failed", "status": "True", "reason": "CapacityExceedsLimit"})
	for i := 0; i < 2; i++ {
		if ok, _ := g.admit(t); ok {
			t.Fatal("a failed request admitted the gang")
		}
	}
	if got := provisioned(cluster, jmmetrics.ProvisioningFailed); got != 1 {
		t.Fatalf("failed = %v, want 1", got)
	}
}

// A request that expires or loses capacity is rebuilt: each request's outcome counts once,
// and the gang stays provisioning for the new request.
func TestGangRebuildOutcomesCountedOncePerRequest(t *testing.T) {
	for _, c := range []struct{ condition, result string }{
		{"BookingExpired", jmmetrics.ProvisioningBookingExpired},
		{"CapacityRevoked", jmmetrics.ProvisioningCapacityRevoked},
	} {
		cluster := "cluster-stage-" + c.result
		g := newStageGang(t, cluster)
		_, state := g.admit(t)
		first := state.ProvisioningRequest
		setPRConditions(t, g.dyn, "team-a", first,
			map[string]interface{}{"type": c.condition, "status": "True", "reason": "Lost"})
		if ok, _ := g.admit(t); ok {
			t.Fatalf("%s: admitted", c.condition)
		}
		_, state = g.admit(t)
		if state.ProvisioningRequest == first || state.ProvisioningAttempt != 2 ||
			state.Stage != v1.ExternalStageProvisioning {
			t.Fatalf("%s: state after rebuild = %+v", c.condition, state)
		}
		setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
			map[string]interface{}{"type": c.condition, "status": "True", "reason": "LostAgain"})
		g.admit(t)
		g.admit(t)
		if got := provisioned(cluster, c.result); got != 2 {
			t.Fatalf("%s = %v, want one per request (2)", c.result, got)
		}
		jmmetrics.DeleteClusterSeries(cluster)
	}
}

// A redispatch admitted before its queue wait was written starts its stage again, also
// when the earlier dispatch left the workload in the stage it enters.
func TestAdmitRedispatchRestartsStageOfSameName(t *testing.T) {
	const cluster = "cluster-stage-restart"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := gpuWorkload()
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	v1.SetLabel(w, v1.WorkloadDispatchCntLabel, "1")
	since := metav1.NewTime(time.Now().Add(-20 * time.Minute))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode:      v1.ExternalPlacementKubeScheduler,
		DispatchGeneration: 1,
		Stage:              v1.ExternalStageWaitingNode,
		StageSince:         &since,
		StageReason:        "QueuedAtSite",
	}
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).Build()
	r := &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: stageDynamic()}

	if _, err := r.ensureExternalSchedulerState(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	state := storedState(t, cli, w.Name)
	if state.DispatchGeneration != 2 || state.Stage != v1.ExternalStageWaitingNode || state.StageReason != "" ||
		state.StageSince == nil || time.Since(state.StageSince.Time) > time.Minute {
		t.Fatalf("state = %+v, want generation 2 in waiting_node from now", state)
	}
	if n, sum := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageWaitingNode); n != 1 || sum < 1190 {
		t.Fatalf("waiting_node observations = %d (%vs), want one of about twenty minutes", n, sum)
	}
}

// failStatusPatches makes the next n status writes fail as an unreachable API server would.
func failStatusPatches(n *int) interceptor.Funcs {
	return interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if *n > 0 {
				*n--
				return apierrors.NewServiceUnavailable("unavailable")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}
}

// An outcome whose write fails is not acted on: the pass fails, and the next one records
// and counts it before the gang is admitted or its request rebuilt.
func TestGangOutcomeActedOnOnlyOnceRecorded(t *testing.T) {
	for _, c := range []struct {
		condition, status, result string
	}{
		{"Provisioned", "True", jmmetrics.ProvisioningProvisioned},
		{"BookingExpired", "True", jmmetrics.ProvisioningBookingExpired},
	} {
		cluster := "cluster-stage-lost-" + c.result
		failures := 0
		g := newStageGang(t, cluster, failStatusPatches(&failures))
		_, state := g.admit(t)
		first := state.ProvisioningRequest
		setPRConditions(t, g.dyn, "team-a", first,
			map[string]interface{}{"type": c.condition, "status": c.status, "reason": "Done"})

		failures = 1
		stored := &v1.Workload{}
		if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, stored); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := g.r.admitExternalViaScheduler(context.Background(), stored, g.ws); err == nil || ok {
			t.Fatalf("%s: a pass whose outcome was not recorded returned ok=%v err=%v", c.condition, ok, err)
		}
		if state = storedState(t, g.cli, g.w.Name); state.ProvisioningRequest != first {
			t.Fatalf("%s: request acted on before its outcome was recorded: %+v", c.condition, state)
		}

		ok, state := g.admit(t)
		if got := provisioned(cluster, c.result); got != 1 {
			t.Fatalf("%s: %s = %v, want 1", c.condition, c.result, got)
		}
		if c.result == jmmetrics.ProvisioningProvisioned && (!ok || state.Stage != v1.ExternalStageWaitingNode) {
			t.Fatalf("admitted pass: ok=%v state=%+v, want waiting_node", ok, state)
		}
		jmmetrics.DeleteClusterSeries(cluster)
	}
}

// A wait whose write fails is not acted on, so the pass goes on and the workload keeps
// showing why it waits; the next pass records it.
func TestGangWaitShownWhenItsWriteFails(t *testing.T) {
	const cluster = "cluster-stage-wait-lost"
	defer jmmetrics.DeleteClusterSeries(cluster)
	failures := 0
	g := newStageGang(t, cluster, failStatusPatches(&failures))
	_, state := g.admit(t)
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Provisioned", "status": "False", "reason": "CapacityUnavailable"})

	failures = 1
	stored := &v1.Workload{}
	if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, stored); err != nil {
		t.Fatal(err)
	}
	ok, wait, err := g.r.admitExternalViaScheduler(context.Background(), stored, g.ws)
	if err != nil || ok || !strings.HasPrefix(wait.message, ExternalCapacityUnavailableReason) {
		t.Fatalf("pass with a lost wait write: ok=%v reason=%q err=%v, want the wait reason", ok, wait.message, err)
	}
	if _, state = g.admit(t); state.StageReason != "CapacityUnavailable" {
		t.Fatalf("next pass: %+v, want the wait recorded", state)
	}
}

// A retried write of a stage move computes the move again from the fresh object: a stage
// written in between, as queued by a pass that read a stale cache, is left once and the
// stage the stale object showed is not observed again.
func TestEnsureExternalSchedulerStateRetryRestagesFromFreshObject(t *testing.T) {
	const cluster = "cluster-stage-stale"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := gpuWorkload()
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	v1.SetLabel(w, v1.WorkloadDispatchCntLabel, "1")
	running := metav1.NewTime(time.Now().Add(-30 * time.Minute))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler, DispatchGeneration: 1,
		Stage: v1.ExternalStageRunning, StageSince: &running,
	}
	written := false
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if written {
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}
				written = true
				current := &v1.Workload{}
				if err := c.Get(ctx, client.ObjectKey{Name: obj.GetName()}, current); err != nil {
					return err
				}
				queued := metav1.NewTime(time.Now().Add(-5 * time.Minute))
				current.Status.ExternalExecution.Stage = v1.ExternalStageQueued
				current.Status.ExternalExecution.StageSince = &queued
				if err := c.Status().Update(ctx, current); err != nil {
					return err
				}
				return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, obj.GetName(), nil)
			},
		}).Build()
	r := &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: stageDynamic()}

	if _, err := r.ensureExternalSchedulerState(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if state := storedState(t, cli, w.Name); state.DispatchGeneration != 2 || state.Stage != v1.ExternalStageWaitingNode {
		t.Fatalf("state = %+v, want generation 2 in waiting_node", state)
	}
	if n, _ := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageRunning); n != 0 {
		t.Fatalf("running observed %d times from the stale object, want 0", n)
	}
	if n, sum := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageQueued); n != 1 || sum < 290 || sum > 400 {
		t.Fatalf("queued observations = %d (%vs), want one of about five minutes", n, sum)
	}
}

// conflictOnce fails the first status patch with a conflict and lets the others through.
func conflictOnce() interceptor.Funcs {
	conflicted := false
	return interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if conflicted {
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}
			conflicted = true
			return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, obj.GetName(), nil)
		},
	}
}

// A generation that a pass read from a stale cache finds already stored on its retry is
// taken as it is: its stage is not restarted and its request is kept.
func TestEnsureExternalSchedulerStateRetryKeepsStoredGeneration(t *testing.T) {
	const cluster = "cluster-stage-stored-generation"
	defer jmmetrics.DeleteClusterSeries(cluster)
	stored := gpuWorkload()
	v1.SetLabel(stored, v1.ClusterIdLabel, cluster)
	v1.SetLabel(stored, v1.WorkloadDispatchCntLabel, "1")
	since := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	stored.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler, DispatchGeneration: 2,
		ProvisioningRequest: "pr-1", ProvisioningAttempt: 1,
		Stage: v1.ExternalStageWaitingNode, StageSince: &since,
	}
	stale := stored.DeepCopy()
	running := metav1.NewTime(time.Now().Add(-30 * time.Minute))
	stale.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler, DispatchGeneration: 1,
		Stage: v1.ExternalStageRunning, StageSince: &running,
	}
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(stored).WithObjects(stored).
		WithInterceptorFuncs(conflictOnce()).Build()
	r := &SchedulerReconciler{Client: cli, dataPlaneDynamicOverride: stageDynamic()}

	state, err := r.ensureExternalSchedulerState(context.Background(), stale)
	if err != nil {
		t.Fatal(err)
	}
	if state.DispatchGeneration != 2 || state.ProvisioningRequest != "pr-1" {
		t.Fatalf("returned state = %+v, want the stored one", state)
	}
	after := storedState(t, cli, stored.Name)
	if after.ProvisioningRequest != "pr-1" || after.Stage != v1.ExternalStageWaitingNode ||
		!after.StageSince.Equal(&since) {
		t.Fatalf("stored state = %+v, want it kept", after)
	}
	for _, stage := range []string{v1.ExternalStageRunning, v1.ExternalStageWaitingNode} {
		if n, _ := stageObservations(t, cluster, stored.Spec.Workspace, stage); n != 0 {
			t.Fatalf("%s observed %d times, want 0", stage, n)
		}
	}
}

// An outcome that a pass read from a stale cache finds already recorded on its retry is not
// counted again.
func TestGangOutcomeFoundRecordedOnRetryCountedOnce(t *testing.T) {
	const cluster = "cluster-stage-outcome-stale"
	defer jmmetrics.DeleteClusterSeries(cluster)
	armed := false
	g := newStageGang(t, cluster, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if armed {
				armed = false
				return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, obj.GetName(), nil)
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	_, state := g.admit(t)
	stale := &v1.Workload{}
	if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, stale); err != nil {
		t.Fatal(err)
	}
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Provisioned", "status": "True", "reason": "Provisioned"})
	if ok, _ := g.admit(t); !ok {
		t.Fatal("not admitted once provisioned")
	}
	if got := provisioned(cluster, jmmetrics.ProvisioningProvisioned); got != 1 {
		t.Fatalf("provisioned = %v after the first record, want 1", got)
	}

	armed = true
	ok, _, err := g.r.admitExternalViaScheduler(context.Background(), stale, g.ws)
	if err != nil || !ok {
		t.Fatalf("pass from a stale object: ok=%v err=%v", ok, err)
	}
	if got := provisioned(cluster, jmmetrics.ProvisioningProvisioned); got != 1 {
		t.Fatalf("provisioned = %v after a stale pass, want 1", got)
	}
}

// A rebuilt request whose first observed outcome equals the earlier request's is counted:
// the earlier request's condition is not taken as this one's.
// The outcome of a rebuilt request still explains the wait until the next request reports
// one of its own.
func TestGangRebuildKeepsEarlierOutcomeShown(t *testing.T) {
	const cluster = "cluster-stage-carried"
	defer jmmetrics.DeleteClusterSeries(cluster)
	g := newStageGang(t, cluster)
	_, state := g.admit(t)
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "BookingExpired", "status": "True", "reason": "Lost"})
	g.admit(t)

	_, state = g.admit(t)
	if state.ProvisioningAttempt != 2 || state.ProvisioningRequest == "" {
		t.Fatalf("state after the next request = %+v", state)
	}
	if !strings.HasPrefix(state.ProvisioningCondition, "BookingExpired=True/Lost") {
		t.Fatalf("condition = %q, want the earlier outcome kept", state.ProvisioningCondition)
	}
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest,
		map[string]interface{}{"type": "Provisioned", "status": "False", "reason": "CapacityUnavailable"})
	if _, state = g.admit(t); state.ProvisioningCondition != "Provisioned=False/CapacityUnavailable" {
		t.Fatalf("condition = %q, want the next request's own outcome", state.ProvisioningCondition)
	}
}

func TestGangRebuildCountsSameFirstOutcome(t *testing.T) {
	const cluster = "cluster-stage-same-outcome"
	defer jmmetrics.DeleteClusterSeries(cluster)
	g := newStageGang(t, cluster)
	_, state := g.admit(t)
	expired := map[string]interface{}{"type": "BookingExpired", "status": "True", "reason": "Lost"}
	setPRConditions(t, g.dyn, "team-a", state.ProvisioningRequest, expired)
	g.admit(t)
	state = storedState(t, g.cli, g.w.Name)
	if state.ProvisioningAttempt != 2 || state.ProvisioningCondition == "" {
		t.Fatalf("state after rebuild = %+v", state)
	}

	// The next request already reports the same outcome when it is first read.
	next, err := externalProvisioningRequestName(g.w, state.DispatchGeneration, 2)
	if err != nil {
		t.Fatal(err)
	}
	pr := buildProvisioningRequest("team-a", next, "pt", 2, g.w.Name, "")
	_ = unstructured.SetNestedSlice(pr.Object, []interface{}{expired}, "status", "conditions")
	if _, err = g.dyn.Resource(provisioningRequestGVR).Namespace("team-a").Create(context.Background(), pr, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	g.admit(t)
	if got := provisioned(cluster, jmmetrics.ProvisioningBookingExpired); got != 2 {
		t.Fatalf("booking_expired = %v, want one per request (2)", got)
	}
}

// A gang waiting for its ProvisioningRequest is not in the SaFE queue any more: the queue
// status written for its wait keeps its stage.
func TestUpdateUnScheduledKeepsStageOfNextGeneration(t *testing.T) {
	const cluster = "cluster-stage-waiting-pr"
	defer jmmetrics.DeleteClusterSeries(cluster)
	g := newStageGang(t, cluster)
	_, state := g.admit(t)
	if state.Stage != v1.ExternalStageProvisioning {
		t.Fatalf("stage = %+v, want provisioning", state)
	}
	stored := &v1.Workload{}
	if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, stored); err != nil {
		t.Fatal(err)
	}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team-a",
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster
	g.r.updateUnScheduled(context.Background(), []*v1.Workload{stored},
		map[string]queueWait{stored.Name: {message: ExternalWaitingPRReason}}, external)

	after := storedState(t, g.cli, g.w.Name)
	if after.Stage != v1.ExternalStageProvisioning || !after.StageSince.Equal(state.StageSince) ||
		after.StageReason != state.StageReason {
		t.Fatalf("stage after the queue write = %+v, want provisioning kept", after)
	}
	if n, _ := stageObservations(t, cluster, "team-a", v1.ExternalStageProvisioning); n != 0 {
		t.Fatalf("provisioning observed %d times, want 0", n)
	}
	got := &v1.Workload{}
	if err := g.cli.Get(context.Background(), client.ObjectKey{Name: g.w.Name}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Message != ExternalWaitingPRReason {
		t.Fatalf("message = %q, want the queue status written", got.Status.Message)
	}
}

func unscheduledWorkload(name, cluster string, dispatchCount int) *v1.Workload {
	w := gpuWorkload()
	w.Name = name
	w.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	if dispatchCount > 0 {
		v1.SetLabel(w, v1.WorkloadDispatchCntLabel, strconv.Itoa(dispatchCount))
	}
	return w
}

// A workload waiting in the queue of an external workspace records queued with the
// queue status; one of another workspace records no stage.
func TestUpdateUnScheduledRecordsQueuedStage(t *testing.T) {
	const cluster = "cluster-stage-queue"
	defer jmmetrics.DeleteClusterSeries(cluster)
	first := unscheduledWorkload("w-first", cluster, 0)
	again := unscheduledWorkload("w-again", cluster, 1)
	since := metav1.NewTime(time.Now().Add(-5 * time.Minute))
	again.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler, DispatchGeneration: 1,
		Stage: v1.ExternalStageRunning, StageSince: &since,
	}
	native := unscheduledWorkload("w-native", cluster, 0)
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).
		WithStatusSubresource(&v1.Workload{}).WithObjects(first, again, native).Build()
	r := &SchedulerReconciler{Client: cli}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: first.Spec.Workspace,
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster

	r.updateUnScheduled(context.Background(), []*v1.Workload{first, again},
		map[string]queueWait{first.Name: {message: "waiting"}, again.Name: {message: "waiting"}}, external)
	state := storedState(t, cli, first.Name)
	if state.Stage != v1.ExternalStageQueued || state.StageSince == nil ||
		!state.StageSince.Time.Equal(first.CreationTimestamp.Time) || state.PlacementMode != "" {
		t.Fatalf("first queue: %+v, want queued since creation", state)
	}
	// Back in the queue for a redispatch: queued again, from the stage it was in.
	state = storedState(t, cli, again.Name)
	if state.Stage != v1.ExternalStageQueued || state.DispatchGeneration != 1 {
		t.Fatalf("redispatch: %+v, want queued", state)
	}
	if n, _ := stageObservations(t, cluster, first.Spec.Workspace, v1.ExternalStageRunning); n != 1 {
		t.Fatalf("running observed %d times, want 1", n)
	}

	nativeWs := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: first.Spec.Workspace}}
	r.updateUnScheduled(context.Background(), []*v1.Workload{native},
		map[string]queueWait{native.Name: {message: "waiting"}}, nativeWs)
	stored := &v1.Workload{}
	if err := cli.Get(context.Background(), client.ObjectKey{Name: native.Name}, stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.QueuePosition != 1 || stored.Status.ExternalExecution != nil {
		t.Fatalf("native workload: position=%d external=%+v", stored.Status.QueuePosition, stored.Status.ExternalExecution)
	}
}

// A workload queued before its stage was recorded gets queued although its position and
// message stay the same; once recorded, a pass with nothing changed writes nothing.
func TestUpdateUnScheduledRecordsQueuedStageOfUnchangedWorkload(t *testing.T) {
	const cluster = "cluster-stage-queue-kept"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := unscheduledWorkload("w-kept", cluster, 0)
	w.Status.QueuePosition = 1
	w.Status.Message = "waiting"
	jobutils.SyncAdminSchedulingCondition(w, "waiting")
	writes := 0
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).
		WithStatusSubresource(&v1.Workload{}).WithObjects(w).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				writes++
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &SchedulerReconciler{Client: cli}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: w.Spec.Workspace,
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster
	pass := func() {
		stored := &v1.Workload{}
		if err := cli.Get(context.Background(), client.ObjectKey{Name: w.Name}, stored); err != nil {
			t.Fatal(err)
		}
		r.updateUnScheduled(context.Background(), []*v1.Workload{stored},
			map[string]queueWait{w.Name: {message: "waiting"}}, external)
	}

	pass()
	if state := storedState(t, cli, w.Name); state == nil || state.Stage != v1.ExternalStageQueued {
		t.Fatalf("state = %+v, want queued", state)
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want 1", writes)
	}
	pass()
	if writes != 1 {
		t.Fatalf("writes after an unchanged pass = %d, want 1", writes)
	}
}

// The queue reason of a queued external workload is written with its queue status, once:
// a pass that leaves it unchanged writes nothing, and a new reason keeps the stage start.
// The reason comes from the wait, not from its message; a wait without one is Other.
func TestUpdateUnScheduledRecordsQueueReason(t *testing.T) {
	const cluster = "cluster-stage-queue-reason"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := unscheduledWorkload("workload-1", cluster, 0)
	writes := 0
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).
		WithStatusSubresource(&v1.Workload{}).WithObjects(w).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				writes++
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &SchedulerReconciler{Client: cli}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: w.Spec.Workspace,
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster
	pass := func(wait queueWait) {
		stored := &v1.Workload{}
		if err := cli.Get(context.Background(), client.ObjectKey{Name: w.Name}, stored); err != nil {
			t.Fatal(err)
		}
		r.updateUnScheduled(context.Background(), []*v1.Workload{stored},
			map[string]queueWait{w.Name: wait}, external)
	}

	short := queueWait{message: "waiting for gpu", reason: jmmetrics.QueueReasonInsufficientResources}
	pass(short)
	state := storedState(t, cli, w.Name)
	if state.Stage != v1.ExternalStageQueued || state.StageReason != jmmetrics.QueueReasonInsufficientResources {
		t.Fatalf("state = %+v, want queued with %s", state, jmmetrics.QueueReasonInsufficientResources)
	}
	since := state.StageSince
	if writes != 1 {
		t.Fatalf("writes = %d, want 1", writes)
	}
	pass(short)
	if writes != 1 {
		t.Fatalf("writes after an unchanged pass = %d, want 1", writes)
	}

	pass(queueWait{message: "waiting for gpu", reason: jmmetrics.QueueReasonUserQuota})
	state = storedState(t, cli, w.Name)
	if state.StageReason != jmmetrics.QueueReasonUserQuota || !state.StageSince.Equal(since) {
		t.Fatalf("state = %+v, want %s since %v", state, jmmetrics.QueueReasonUserQuota, since)
	}
	if writes != 2 {
		t.Fatalf("writes after a new reason = %d, want 2", writes)
	}

	pass(queueWait{message: InsufficientReason + ", no gpu available"})
	if state = storedState(t, cli, w.Name); state.StageReason != jmmetrics.QueueReasonOther {
		t.Fatalf("state = %+v, want %s for a wait without a reason", state, jmmetrics.QueueReasonOther)
	}
	if n, _ := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageQueued); n != 0 {
		t.Fatalf("queued observed %d times, want 0", n)
	}
}

// A workload queued before its queue reason was recorded gets it although its position
// and message stay the same.
func TestUpdateUnScheduledRecordsQueueReasonOfOldObject(t *testing.T) {
	const cluster = "cluster-stage-queue-reason-old"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := unscheduledWorkload("workload-1", cluster, 0)
	since := metav1.NewTime(w.CreationTimestamp.Time)
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{Stage: v1.ExternalStageQueued, StageSince: &since}
	w.Status.QueuePosition = 1
	w.Status.Message = DependencyReason
	jobutils.SyncAdminSchedulingCondition(w, DependencyReason)
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).
		WithStatusSubresource(&v1.Workload{}).WithObjects(w).Build()
	r := &SchedulerReconciler{Client: cli}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: w.Spec.Workspace,
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster

	stored := &v1.Workload{}
	if err := cli.Get(context.Background(), client.ObjectKey{Name: w.Name}, stored); err != nil {
		t.Fatal(err)
	}
	r.updateUnScheduled(context.Background(), []*v1.Workload{stored},
		map[string]queueWait{w.Name: {message: DependencyReason, reason: jmmetrics.QueueReasonDependency}}, external)
	state := storedState(t, cli, w.Name)
	if state.StageReason != jmmetrics.QueueReasonDependency || !state.StageSince.Equal(&since) {
		t.Fatalf("state = %+v, want %s since creation", state, jmmetrics.QueueReasonDependency)
	}
}

// A workload with no reason of its own behind another is recorded as QueuedBehind.
func TestUpdateUnScheduledRecordsQueuedBehind(t *testing.T) {
	const cluster = "cluster-stage-queued-behind"
	defer jmmetrics.DeleteClusterSeries(cluster)
	first := unscheduledWorkload("workload-1", cluster, 0)
	second := unscheduledWorkload("workload-2", cluster, 0)
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).
		WithStatusSubresource(&v1.Workload{}).WithObjects(first, second).Build()
	r := &SchedulerReconciler{Client: cli}
	external := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: first.Spec.Workspace,
		Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}}
	external.Spec.Cluster = cluster

	r.updateUnScheduled(context.Background(), []*v1.Workload{first, second}, map[string]queueWait{
		first.Name: {message: CronjobReason, reason: jmmetrics.QueueReasonScheduledStart},
	}, external)
	if state := storedState(t, cli, second.Name); state.StageReason != jmmetrics.QueueReasonQueuedBehind {
		t.Fatalf("state = %+v, want %s", state, jmmetrics.QueueReasonQueuedBehind)
	}
}

// A retried state write keeps a stage the syncer recorded since the caller read the
// workload, when the caller does not change the stage.
func TestPatchExternalStateRetryKeepsNewerStage(t *testing.T) {
	w := gpuWorkload()
	since := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler, DispatchGeneration: 1,
		Stage: v1.ExternalStageRunning, StageSince: &since,
	}
	conflicted := false
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if conflicted {
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				}
				conflicted = true
				// The syncer records releasing before this write lands.
				current := &v1.Workload{}
				if err := c.Get(ctx, client.ObjectKey{Name: obj.GetName()}, current); err != nil {
					return err
				}
				current.Status.ExternalExecution.Stage = v1.ExternalStageReleasing
				if err := c.Status().Update(ctx, current); err != nil {
					return err
				}
				return apierrors.NewConflict(schema.GroupResource{Resource: "workloads"}, obj.GetName(), nil)
			},
		}).Build()
	r := &SchedulerReconciler{Client: cli}
	updated := w.Status.ExternalExecution.DeepCopy()
	updated.DispatchGeneration = 0
	if err := r.patchExternalState(context.Background(), w, updated); err != nil {
		t.Fatal(err)
	}
	state := storedState(t, cli, w.Name)
	if state.DispatchGeneration != 0 || state.Stage != v1.ExternalStageReleasing {
		t.Fatalf("state = %+v, want generation cleared and releasing kept", state)
	}
}

// The scheduler repairs the stage of an ended workload that the pod syncer left: it is
// checked again while pods remain, and removed once none does.
func TestReconcileReleasesStageOfEndedWorkload(t *testing.T) {
	const cluster = "cluster-stage-repair"
	defer jmmetrics.DeleteClusterSeries(cluster)
	w := gpuWorkload()
	v1.SetLabel(w, v1.ClusterIdLabel, cluster)
	w.Status.Phase = v1.WorkloadSucceeded
	since := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	w.Status.ExternalExecution = &v1.WorkloadExternalExecution{
		PlacementMode: v1.ExternalPlacementKubeScheduler,
		Stage:         v1.ExternalStageReleasing, StageSince: &since,
	}
	cli := fake.NewClientBuilder().WithScheme(stageScheme()).WithStatusSubresource(w).WithObjects(w).
		WithIndex(&v1.Workload{}, dependentIndex, func(client.Object) []string { return nil }).Build()
	r := &SchedulerReconciler{Client: cli, clusterClientSets: commonutils.NewObjectManager(),
		KeyedController: testSchedulerQueue(t)}
	remaining := 1
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyFunc(syncer.GetClusterClientSets, func(*commonutils.ObjectManager, string) (*syncer.ClusterClientSets, error) {
		return &syncer.ClusterClientSets{}, nil
	})
	patches.ApplyFunc(syncer.ReleaseExternalStage, func(_ context.Context, _ client.Client, _ *syncer.ClusterClientSets,
		w *v1.Workload) (jobutils.ExternalStageChange, bool) {
		if remaining > 0 {
			return jobutils.AdvanceExternalStage(w.Status.ExternalExecution, v1.ExternalStageReleasing, "", time.Now(), false)
		}
		return jobutils.ClearExternalStage(w.Status.ExternalExecution, time.Now())
	})
	request := ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: w.Name}}

	result, err := r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != externalStageReleaseRetry {
		t.Fatalf("with a pod left: result=%+v err=%v, want a later check", result, err)
	}
	if state := storedState(t, cli, w.Name); state.Stage != v1.ExternalStageReleasing {
		t.Fatalf("stage = %q, want releasing", state.Stage)
	}

	remaining = 0
	result, err = r.Reconcile(context.Background(), request)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("with no pod left: result=%+v err=%v", result, err)
	}
	if state := storedState(t, cli, w.Name); state.Stage != "" {
		t.Fatalf("stage = %q, want it removed", state.Stage)
	}
	if n, _ := stageObservations(t, cluster, w.Spec.Workspace, v1.ExternalStageReleasing); n != 1 {
		t.Fatalf("releasing observed %d times, want 1", n)
	}
}

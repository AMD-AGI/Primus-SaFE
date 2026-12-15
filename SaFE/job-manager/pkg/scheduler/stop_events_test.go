/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
)

// stopEventFixture returns a stopped workload with the given stop reason and a data plane with two of its pods
// and one pod of another workload.
func stopEventFixture(reason string) (*v1.Workload, *k8sfake.Clientset, *syncer.ClusterClientSets) {
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "w1", UID: types.UID("11111111-2222-3333-4444-555555555555")},
		Spec:       v1.WorkloadSpec{Workspace: "ws1"},
	}
	if reason != "" {
		v1.SetAnnotation(workload, v1.WorkloadStopReasonAnnotation, reason)
	}
	workload.Status.Conditions = []metav1.Condition{{
		Type: string(v1.AdminStopped), Status: metav1.ConditionTrue, Message: "the workload has timed out",
	}}
	pod := func(name, workloadId string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ws1", UID: types.UID("uid-" + name),
			Labels: map[string]string{v1.WorkloadIdLabel: workloadId},
		}}
	}
	clientSet := k8sfake.NewSimpleClientset(pod("w1-0", "w1"), pod("w1-1", "w1"), pod("other-0", "other"))
	sets := &syncer.ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", clientSet))
	return workload, clientSet, sets
}

// listStopEvents returns the events of the data plane.
func listStopEvents(t *testing.T, clientSet *k8sfake.Clientset) []corev1.Event {
	t.Helper()
	list, err := clientSet.CoreV1().Events(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	return list.Items
}

// Each pod of the stopped workload gets one event with the reason, the message and the workload; the pods of
// other workloads get none.
func TestRecordStopEventsWritesOneEventPerPod(t *testing.T) {
	workload, clientSet, sets := stopEventFixture("timeout")
	r := &SchedulerReconciler{}
	r.recordStopEvents(context.Background(), sets, workload)

	events := listStopEvents(t, clientSet)
	require.Len(t, events, 2)
	for _, e := range events {
		require.Equal(t, "Pod", e.InvolvedObject.Kind)
		require.Equal(t, "TimedOut", e.Reason)
		require.Equal(t, "workload=w1 stopReason=timeout actor=platform: the workload has timed out", e.Message)
		require.Contains(t, []string{"w1-0", "w1-1"}, e.InvolvedObject.Name)
	}
}

// The event reason names the stop reason; an unknown stop reason keeps the generic reason.
func TestRecordStopEventsReasonPerStopReason(t *testing.T) {
	for stopReason, want := range map[string]string{
		"low_utilization": "LowUtilizationReclaimed",
		"timeout":         "TimedOut",
		"pending_timeout": "PendingTimedOut",
		"manual":          "StoppedByUser",
		"owner_cascade":   "OwnerEnded",
		"unspecified":     "WorkloadStopped",
		"other":           "WorkloadStopped",
	} {
		workload, clientSet, sets := stopEventFixture(stopReason)
		(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
		events := listStopEvents(t, clientSet)
		require.Len(t, events, 2, stopReason)
		for _, e := range events {
			require.Equal(t, want, e.Reason, stopReason)
		}
	}
}

// A manual stop names the id of the user who stopped the workload; one without a recorded user names nobody. A
// value holding ": " is quoted, so the fields still end at the first ": " outside quotes.
func TestRecordStopEventsNamesTheStoppingUser(t *testing.T) {
	for user, want := range map[string]string{
		"9f2c41d07ab3": "workload=w1 stopReason=manual actor=user:9f2c41d07ab3: the workload is stopped by alice",
		"a: b":         `workload=w1 stopReason=manual actor="user:a: b": the workload is stopped by alice`,
		"":             "workload=w1 stopReason=manual: the workload is stopped by alice",
	} {
		workload, clientSet, sets := stopEventFixture("manual")
		if user != "" {
			v1.SetAnnotation(workload, v1.WorkloadStoppedByAnnotation, user)
		}
		workload.Status.Conditions[0].Message = "the workload is stopped by alice"
		(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
		events := listStopEvents(t, clientSet)
		require.Len(t, events, 2, user)
		for _, e := range events {
			require.Equal(t, "StoppedByUser", e.Reason, user)
			require.Equal(t, want, e.Message, user)
		}
	}
}

// The actor is the platform for every stop that SaFE decided, and absent where it is not known: a workload
// deleted without a reason, and one that ended by itself before it was deleted. A stopped-by annotation on a stop
// that is not manual is not an actor.
func TestStopEventMessageActor(t *testing.T) {
	for reason, want := range map[string]string{
		"timeout":         "workload=w1 stopReason=timeout actor=platform",
		"low_utilization": "workload=w1 stopReason=low_utilization actor=platform",
		"owner_cascade":   "workload=w1 stopReason=owner_cascade actor=platform",
		"unspecified":     "workload=w1 stopReason=unspecified actor=platform",
		"ended":           "workload=w1 stopReason=ended",
		"deleted":         "workload=w1 stopReason=deleted",
		"manual":          "workload=w1 stopReason=manual",
	} {
		workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}}
		if reason != "manual" {
			v1.SetAnnotation(workload, v1.WorkloadStoppedByAnnotation, "alice")
		}
		require.Equal(t, want, stopEventMessage(workload, reason), reason)
	}
}

// A field value that would not read back as one key=value field is quoted.
func TestQuoteEventField(t *testing.T) {
	for value, want := range map[string]string{
		"user:alice":      "user:alice",
		"user:用户":         "user:用户",
		"user:a.b@x":      "user:a.b@x",
		"user:Alice Chen": `"user:Alice Chen"`,
		`user:a"b`:        `"user:a\"b"`,
		"user:a\tb":       `"user:a\tb"`,
	} {
		require.Equal(t, want, quoteEventField(value), value)
	}
}

// A workload deleted without a stop reason gets WorkloadDeleted while it runs and WorkloadEnded once its phase
// has ended, only on the pods that have not terminated.
func TestRecordStopEventsWithoutReason(t *testing.T) {
	for phase, want := range map[v1.WorkloadPhase]string{
		v1.WorkloadRunning: "WorkloadDeleted",
		v1.WorkloadFailed:  "WorkloadEnded",
	} {
		workload, clientSet, sets := stopEventFixture("")
		now := metav1.Now()
		workload.DeletionTimestamp = &now
		workload.Status.Phase = phase
		workload.Status.Conditions = nil
		failed, err := clientSet.CoreV1().Pods("ws1").Get(context.Background(), "w1-1", metav1.GetOptions{})
		require.NoError(t, err)
		failed.Status.Phase = corev1.PodFailed
		_, err = clientSet.CoreV1().Pods("ws1").UpdateStatus(context.Background(), failed, metav1.UpdateOptions{})
		require.NoError(t, err)

		(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
		events := listStopEvents(t, clientSet)
		require.Len(t, events, 1, phase)
		require.Equal(t, "w1-0", events[0].InvolvedObject.Name, phase)
		require.Equal(t, want, events[0].Reason, phase)
	}
}

// A workload that ended by itself and is deleted after all its pods terminated leaves no event.
func TestRecordStopEventsSkipsEndedWorkloadWithoutLivePods(t *testing.T) {
	workload, clientSet, sets := stopEventFixture("")
	workload.Status.Phase = v1.WorkloadSucceeded
	for _, name := range []string{"w1-0", "w1-1"} {
		pod, err := clientSet.CoreV1().Pods("ws1").Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		pod.Status.Phase = corev1.PodSucceeded
		_, err = clientSet.CoreV1().Pods("ws1").UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Empty(t, listStopEvents(t, clientSet))
}

// Recording again, in this process or after a restart, writes no second event for a pod.
func TestRecordStopEventsIsRepeatable(t *testing.T) {
	workload, clientSet, sets := stopEventFixture("manual")
	r := &SchedulerReconciler{}
	r.recordStopEvents(context.Background(), sets, workload)
	r.recordStopEvents(context.Background(), sets, workload)
	require.Len(t, listStopEvents(t, clientSet), 2)

	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Len(t, listStopEvents(t, clientSet), 2)
}

// A pod of the workload in another namespace, as a CICD runner set listener in the controller namespace, gets
// its event too, and a pod created after an earlier call gets its event on the next call.
func TestRecordStopEventsCoversEveryNamespaceAndLaterPods(t *testing.T) {
	workload, clientSet, sets := stopEventFixture("owner_cascade")
	listener := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "listener-0", Namespace: "arc-system", UID: "uid-listener",
		Labels: map[string]string{v1.WorkloadIdLabel: "w1"},
	}}
	_, err := clientSet.CoreV1().Pods("arc-system").Create(context.Background(), listener, metav1.CreateOptions{})
	require.NoError(t, err)

	r := &SchedulerReconciler{}
	r.recordStopEvents(context.Background(), sets, workload)
	require.Len(t, listStopEvents(t, clientSet), 3)

	later := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "w1-2", Namespace: "ws1", UID: "uid-w1-2",
		Labels: map[string]string{v1.WorkloadIdLabel: "w1"},
	}}
	_, err = clientSet.CoreV1().Pods("ws1").Create(context.Background(), later, metav1.CreateOptions{})
	require.NoError(t, err)
	r.recordStopEvents(context.Background(), sets, workload)
	require.Len(t, listStopEvents(t, clientSet), 4)
}

// A failure to write an event is not an error of the caller, and the pod is tried again on the next call.
func TestRecordStopEventsFailureIsRetried(t *testing.T) {
	workload, clientSet, sets := stopEventFixture("low_utilization")
	failing := true
	clientSet.PrependReactor("create", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("events unavailable")
		}
		return false, nil, nil
	})
	r := &SchedulerReconciler{}
	r.recordStopEvents(context.Background(), sets, workload)
	require.Empty(t, listStopEvents(t, clientSet))

	failing = false
	r.recordStopEvents(context.Background(), sets, workload)
	require.Len(t, listStopEvents(t, clientSet), 2)
}

// stopEventFixtureIn is stopEventFixture with the data plane named cluster, so that each test reads its own
// series of the process-wide counters.
func stopEventFixtureIn(cluster, reason string) (*v1.Workload, *k8sfake.Clientset, *syncer.ClusterClientSets) {
	resetStopEventSeries(cluster)
	workload, clientSet, _ := stopEventFixture(reason)
	sets := &syncer.ClusterClientSets{}
	sets.SetClientFactory(commonclient.NewClientFactoryWithOnlyClient(context.Background(), cluster, clientSet))
	return workload, clientSet, sets
}

// resetStopEventSeries clears the stop event series of a cluster, so that a test run again in the same process
// (-count) starts from zero.
func resetStopEventSeries(cluster string) {
	labels := prometheus.Labels{"cluster": cluster}
	jmmetrics.StopEventRunsTotal.DeletePartialMatch(labels)
	jmmetrics.StopEventsTotal.DeletePartialMatch(labels)
}

func runsOf(cluster, outcome string) float64 {
	return testutil.ToFloat64(jmmetrics.StopEventRunsTotal.WithLabelValues(cluster, outcome))
}

func eventsOf(cluster, reason, result string) float64 {
	return testutil.ToFloat64(jmmetrics.StopEventsTotal.WithLabelValues(cluster, reason, result))
}

// Each pod is counted by result under the cluster and event reason, and the call once as recorded; recording
// again counts the existing events, not new ones.
func TestRecordStopEventsCountsPodsAndRuns(t *testing.T) {
	workload, _, sets := stopEventFixtureIn("metrics-created", "timeout")
	r := &SchedulerReconciler{}
	r.recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 2.0, eventsOf("metrics-created", "TimedOut", jmmetrics.StopEventCreated))
	require.Equal(t, 1.0, runsOf("metrics-created", jmmetrics.StopEventRunRecorded))

	r.recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 2.0, eventsOf("metrics-created", "TimedOut", jmmetrics.StopEventCreated))
	require.Equal(t, 2.0, eventsOf("metrics-created", "TimedOut", jmmetrics.StopEventExists))
	require.Equal(t, 2.0, runsOf("metrics-created", jmmetrics.StopEventRunRecorded))
}

// Without a client the call is counted as no_client under the workload's cluster id, and does not panic.
func TestRecordStopEventsCountsMissingClient(t *testing.T) {
	resetStopEventSeries("metrics-no-client")
	workload, _, _ := stopEventFixture("manual")
	v1.SetLabel(workload, v1.ClusterIdLabel, "metrics-no-client")
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), nil, workload)
	require.Equal(t, 1.0, runsOf("metrics-no-client", jmmetrics.StopEventRunNoClient))
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), &syncer.ClusterClientSets{}, workload)
	require.Equal(t, 2.0, runsOf("metrics-no-client", jmmetrics.StopEventRunNoClient))
}

// A workload with no pod left on the data plane is counted as no_pods, with no pod result.
func TestRecordStopEventsCountsNoPods(t *testing.T) {
	workload, _, sets := stopEventFixtureIn("metrics-no-pods", "manual")
	workload.Name = "gone"
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 1.0, runsOf("metrics-no-pods", jmmetrics.StopEventRunNoPods))
	require.Equal(t, 0.0, runsOf("metrics-no-pods", jmmetrics.StopEventRunRecorded))
}

// A failed pod list is counted as list_failed.
func TestRecordStopEventsCountsListFailure(t *testing.T) {
	workload, clientSet, sets := stopEventFixtureIn("metrics-list-failed", "manual")
	clientSet.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 1.0, runsOf("metrics-list-failed", jmmetrics.StopEventRunListFailed))
}

// A pod whose event cannot be written is counted as failed, and a terminated pod of a workload deleted without
// a stop reason as skipped.
func TestRecordStopEventsCountsFailedAndSkipped(t *testing.T) {
	workload, clientSet, sets := stopEventFixtureIn("metrics-failed", "low_utilization")
	clientSet.PrependReactor("create", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("events unavailable")
	})
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 2.0, eventsOf("metrics-failed", "LowUtilizationReclaimed", jmmetrics.StopEventFailed))
	require.Equal(t, 1.0, runsOf("metrics-failed", jmmetrics.StopEventRunRecorded))

	workload, clientSet, sets = stopEventFixtureIn("metrics-skipped", "")
	workload.Status.Phase = v1.WorkloadSucceeded
	done, err := clientSet.CoreV1().Pods("ws1").Get(context.Background(), "w1-1", metav1.GetOptions{})
	require.NoError(t, err)
	done.Status.Phase = corev1.PodSucceeded
	_, err = clientSet.CoreV1().Pods("ws1").UpdateStatus(context.Background(), done, metav1.UpdateOptions{})
	require.NoError(t, err)
	(&SchedulerReconciler{}).recordStopEvents(context.Background(), sets, workload)
	require.Equal(t, 1.0, eventsOf("metrics-skipped", "WorkloadEnded", jmmetrics.StopEventSkipped))
	require.Equal(t, 1.0, eventsOf("metrics-skipped", "WorkloadEnded", jmmetrics.StopEventCreated))
}

// killedSandboxFixture returns a stored workload of the given kind with the given stop reason and no AdminStopped
// condition, the reconciler that holds it, and a data plane with two of its pods.
func killedSandboxFixture(t *testing.T, kind, reason string) (*v1.Workload, *SchedulerReconciler, *k8sfake.Clientset,
	*syncer.ClusterClientSets) {
	t.Helper()
	workload, clientSet, sets := stopEventFixture(reason)
	workload.Spec.GroupVersionKind.Kind = kind
	workload.Status.Conditions = nil
	v1.SetAnnotation(workload, v1.WorkloadStoppedByAnnotation, "9f2c41d07ab3")
	cli := ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(workload).
		WithStatusSubresource(&v1.Workload{}).Build()
	return workload, &SchedulerReconciler{Client: cli}, clientSet, sets
}

// A sandbox deleted with the manual stop reason gets the AdminStopped condition, and its stop events carry the
// condition's message.
func TestMarkSandboxKilledAddsCondition(t *testing.T) {
	workload, r, clientSet, sets := killedSandboxFixture(t, common.SandboxKind, "manual")
	require.NoError(t, r.markSandboxKilled(context.Background(), workload))

	stored := &v1.Workload{}
	require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, stored))
	cond := meta.FindStatusCondition(stored.Status.Conditions, string(v1.AdminStopped))
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionTrue, cond.Status)
	require.Equal(t, "run_0_times", cond.Reason)
	require.Equal(t, "the sandbox is killed by its user", cond.Message)
	require.False(t, cond.LastTransitionTime.IsZero())

	r.recordStopEvents(context.Background(), sets, workload)
	events := listStopEvents(t, clientSet)
	require.Len(t, events, 2)
	for _, e := range events {
		require.Equal(t, "StoppedByUser", e.Reason)
		require.Equal(t,
			"workload=w1 stopReason=manual actor=user:9f2c41d07ab3: the sandbox is killed by its user", e.Message)
	}
}

// A workload that is not a sandbox, a sandbox with another stop reason or none, and a sandbox that has the
// condition already are left as they are.
func TestMarkSandboxKilledLeavesOthers(t *testing.T) {
	for name, tc := range map[string]struct{ kind, reason string }{
		"not a sandbox":  {common.PytorchJobKind, "manual"},
		"timeout":        {common.SandboxKind, "timeout"},
		"without reason": {common.SandboxKind, ""},
	} {
		workload, r, _, _ := killedSandboxFixture(t, tc.kind, tc.reason)
		require.NoError(t, r.markSandboxKilled(context.Background(), workload), name)
		stored := &v1.Workload{}
		require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, stored), name)
		require.Nil(t, meta.FindStatusCondition(stored.Status.Conditions, string(v1.AdminStopped)), name)
	}

	workload, r, _, _ := killedSandboxFixture(t, common.SandboxKind, "manual")
	workload.Status.Conditions = []metav1.Condition{{
		Type: string(v1.AdminStopped), Status: metav1.ConditionTrue, Reason: "run_0_times",
		Message: "the workload is deleted by alice", LastTransitionTime: metav1.Now(),
	}}
	require.NoError(t, r.Status().Update(context.Background(), workload))
	require.NoError(t, r.markSandboxKilled(context.Background(), workload))
	stored := &v1.Workload{}
	require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, stored))
	require.Equal(t, "the workload is deleted by alice",
		meta.FindStatusCondition(stored.Status.Conditions, string(v1.AdminStopped)).Message)
}

// A write that loses against a newer version of the workload is returned, so that the deletion is retried.
func TestMarkSandboxKilledReturnsConflict(t *testing.T) {
	workload, r, _, _ := killedSandboxFixture(t, common.SandboxKind, "manual")
	stale := workload.DeepCopy()
	newer := &v1.Workload{}
	require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, newer))
	v1.SetAnnotation(newer, v1.DescriptionAnnotation, "changed")
	require.NoError(t, r.Update(context.Background(), newer))
	stale.ResourceVersion = "1"

	err := r.markSandboxKilled(context.Background(), stale)
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err))
}

// A write that fails for another reason does not block the deletion, and the stop events still carry the
// condition's message.
func TestMarkSandboxKilledKeepsMessageWhenWriteFails(t *testing.T) {
	workload, r, clientSet, sets := killedSandboxFixture(t, common.SandboxKind, "manual")
	failures := 1
	r.Client = ctrlfake.NewClientBuilder().WithScheme(ttlScheme(t)).WithObjects(workload).
		WithStatusSubresource(&v1.Workload{}).WithInterceptorFuncs(failStatusPatches(&failures)).Build()

	require.NoError(t, r.markSandboxKilled(context.Background(), workload))
	require.Zero(t, failures)
	stored := &v1.Workload{}
	require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, stored))
	require.Nil(t, meta.FindStatusCondition(stored.Status.Conditions, string(v1.AdminStopped)))

	r.recordStopEvents(context.Background(), sets, workload)
	events := listStopEvents(t, clientSet)
	require.Len(t, events, 2)
	for _, e := range events {
		require.Equal(t,
			"workload=w1 stopReason=manual actor=user:9f2c41d07ab3: the sandbox is killed by its user", e.Message)
	}
}

// A sandbox that had ended before it was deleted with the manual stop reason gets no condition.
func TestMarkSandboxKilledSkipsEndedSandbox(t *testing.T) {
	for _, phase := range []v1.WorkloadPhase{v1.WorkloadSucceeded, v1.WorkloadFailed, v1.WorkloadStopped} {
		workload, r, _, _ := killedSandboxFixture(t, common.SandboxKind, "manual")
		workload.Status.Phase = phase
		require.NoError(t, r.markSandboxKilled(context.Background(), workload), phase)
		require.Nil(t, meta.FindStatusCondition(workload.Status.Conditions, string(v1.AdminStopped)), phase)
		stored := &v1.Workload{}
		require.NoError(t, r.Get(context.Background(), ctrlclient.ObjectKey{Name: workload.Name}, stored), phase)
		require.Nil(t, meta.FindStatusCondition(stored.Status.Conditions, string(v1.AdminStopped)), phase)
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func newStopReasonClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func getStopAnnotations(t *testing.T, cli client.Client, name string) (string, string) {
	t.Helper()
	got := &v1.Workload{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Name: name}, got))
	return v1.GetAnnotation(got, v1.WorkloadStopReasonAnnotation), v1.GetAnnotation(got, v1.WorkloadStoppedByAnnotation)
}

// A running workload gets the manual stop reason and the user; without a user only the reason.
func TestRecordManualStop(t *testing.T) {
	for user, wantBy := range map[string]string{"alice": "alice", "": ""} {
		w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Status: v1.WorkloadStatus{Phase: v1.WorkloadRunning}}
		cli := newStopReasonClient(t, w)
		require.NoError(t, RecordManualStop(context.Background(), cli, w, user))
		reason, by := getStopAnnotations(t, cli, "w1")
		require.Equal(t, StopReasonManual, reason, user)
		require.Equal(t, wantBy, by, user)
	}
}

// An earlier stop reason is kept and gets no user; an ended workload gets nothing.
func TestRecordManualStopKeepsEarlierReasonAndSkipsEnded(t *testing.T) {
	timedOut := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1",
		Annotations: map[string]string{v1.WorkloadStopReasonAnnotation: "timeout"}}}
	ended := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w2"}, Status: v1.WorkloadStatus{Phase: v1.WorkloadFailed}}
	cli := newStopReasonClient(t, timedOut, ended)

	require.NoError(t, RecordManualStop(context.Background(), cli, timedOut, "alice"))
	reason, by := getStopAnnotations(t, cli, "w1")
	require.Equal(t, "timeout", reason)
	require.Empty(t, by)

	require.NoError(t, RecordManualStop(context.Background(), cli, ended, "alice"))
	reason, by = getStopAnnotations(t, cli, "w2")
	require.Empty(t, reason)
	require.Empty(t, by)
}

// A stale copy of the workload conflicts instead of writing over a newer state.
func TestRecordManualStopIsGuardedByResourceVersion(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Status: v1.WorkloadStatus{Phase: v1.WorkloadRunning}}
	cli := newStopReasonClient(t, w)
	stale := &v1.Workload{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKey{Name: "w1"}, stale))
	fresh := stale.DeepCopy()
	v1.SetAnnotation(fresh, v1.WorkloadStopReasonAnnotation, "timeout")
	require.NoError(t, cli.Update(context.Background(), fresh))

	require.Error(t, RecordManualStop(context.Background(), cli, stale, "alice"))
	reason, by := getStopAnnotations(t, cli, "w1")
	require.Equal(t, "timeout", reason)
	require.Empty(t, by)
}

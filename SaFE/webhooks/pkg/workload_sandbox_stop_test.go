/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// killableSandbox is a running Workload of the sandbox's user alice (id user-1), with the given annotations.
func killableSandbox(annotations map[string]string) *v1.Workload {
	w := validWorkload()
	v1.SetLabel(w, v1.UserIdLabel, "user-1")
	v1.SetLabel(w, sandboxIDLabel, "sbx-1")
	v1.SetAnnotation(w, v1.UserNameAnnotation, "alice")
	for k, val := range annotations {
		v1.SetAnnotation(w, k, val)
	}
	return w
}

func stopAnnotations(reason, by string) map[string]string {
	a := map[string]string{}
	if reason != "" {
		a[v1.WorkloadStopReasonAnnotation] = reason
	}
	if by != "" {
		a[v1.WorkloadStoppedByAnnotation] = by
	}
	return a
}

func TestMutateSandboxStop(t *testing.T) {
	for _, c := range []struct {
		name               string
		old, new           map[string]string
		wantReason, wantBy string
	}{
		{"a kill names the sandbox's user by id", nil, stopAnnotations("manual", ""), "manual", "user-1"},
		{"the control plane cannot name another user", nil, stopAnnotations("manual", "mallory"), "manual", "user-1"},
		{"another reason is dropped", nil, stopAnnotations("timeout", "mallory"), "", ""},
		{"a reason SaFE writes is not the control plane's to write", nil, stopAnnotations("low_utilization", ""), "", ""},
		{"no reason names nobody", nil, stopAnnotations("", "mallory"), "", ""},
		{"an earlier reason is kept", stopAnnotations("timeout", ""), stopAnnotations("manual", ""), "timeout", ""},
		{"an earlier manual stop keeps its user", stopAnnotations("manual", "bob"), stopAnnotations("manual", "mallory"),
			"manual", "bob"},
		{"an earlier reason cannot be removed", stopAnnotations("low_utilization", ""), stopAnnotations("", ""),
			"low_utilization", ""},
	} {
		oldWorkload := killableSandbox(c.old)
		workload := killableSandbox(c.new)
		mutateSandboxStop(oldWorkload, workload)
		require.Equal(t, c.wantReason, v1.GetAnnotation(workload, v1.WorkloadStopReasonAnnotation), c.name)
		require.Equal(t, c.wantBy, v1.GetAnnotation(workload, v1.WorkloadStoppedByAnnotation), c.name)
	}
}

// The user comes from the Workload before the request: its user id, and its user name only when it has no id.
func TestMutateSandboxStopUser(t *testing.T) {
	oldWorkload := killableSandbox(nil)
	workload := killableSandbox(stopAnnotations("manual", ""))
	v1.SetLabel(workload, v1.UserIdLabel, "user-9")
	mutateSandboxStop(oldWorkload, workload)
	require.Equal(t, "user-1", v1.GetAnnotation(workload, v1.WorkloadStoppedByAnnotation))

	v1.RemoveLabel(oldWorkload, v1.UserIdLabel)
	mutateSandboxStop(oldWorkload, workload)
	require.Equal(t, "alice", v1.GetAnnotation(workload, v1.WorkloadStoppedByAnnotation))
}

// A Workload the control plane creates carries no stop reason: as the first reason recorded it would be kept, and a
// later stop by SaFE (a timeout, low utilization) would read as the user's.
func TestMutateSandboxStopDropsAReasonOnCreate(t *testing.T) {
	for _, reason := range []string{"manual", "timeout"} {
		created := killableSandbox(stopAnnotations(reason, "mallory"))
		mutateSandboxStop(nil, created)
		require.Empty(t, v1.GetAnnotation(created, v1.WorkloadStopReasonAnnotation), reason)
		require.Empty(t, v1.GetAnnotation(created, v1.WorkloadStoppedByAnnotation), reason)
	}
}

// The mutating webhook settles the stop of an update from the sandbox control plane only.
func TestWorkloadMutatorSettlesTheSandboxStop(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("sandbox.admission.enabled", true)
	viper.Set("sandbox.admission.creator", "sandbox-controller")
	m := &WorkloadMutator{Client: fake.NewClientBuilder().WithScheme(newScheme(t)).Build(), decoder: newDecoder(t)}

	stoppedBy := func(username string) (string, bool) {
		req := newRequest(t, admissionv1.Update, killableSandbox(stopAnnotations("manual", "mallory")), killableSandbox(nil))
		req.UserInfo.Username = username
		resp := m.Handle(context.Background(), req)
		require.True(t, resp.Allowed, username)
		for _, p := range resp.Patches {
			if p.Path == "/metadata/annotations/"+v1.WorkloadStoppedByAnnotation {
				value, _ := p.Value.(string)
				return value, true
			}
		}
		return "", false
	}
	by, patched := stoppedBy("sandbox-controller")
	require.True(t, patched)
	require.Equal(t, "user-1", by)

	// Anyone else, as the apiserver, writes the user it names.
	_, patched = stoppedBy("system:serviceaccount:primus-safe:apiserver")
	require.False(t, patched)
}

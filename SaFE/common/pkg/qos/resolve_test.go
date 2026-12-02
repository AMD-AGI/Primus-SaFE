/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package qos

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

func TestResolveFallsThroughEachField(t *testing.T) {
	user := &v1.User{Spec: v1.UserSpec{Qos: &v1.UserQos{
		MaxResources: &v1.ResourceCap{CPU: "32"},
		MaxRuntime:   map[string]int{string(v1.AuthoringScope): 86400},
		Workspaces: map[string]v1.UserQosScope{
			"ws1": {
				MaxResources: &v1.ResourceCap{GPU: "2", CPU: "32"},
				MaxRuntime:   map[string]int{string(v1.AuthoringScope): 3600},
			},
		},
	}}}
	cluster := &v1.Qos{Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{GPU: "8", Memory: "128Gi"},
		MaxRuntime:   map[string]int{string(v1.TrainScope): 7200},
	}}

	got := Resolve(user, cluster, "ws1", string(v1.AuthoringScope))
	if got.GPU != "2" || got.CPU != "32" || got.Memory != "128Gi" || got.RuntimeSeconds != 3600 {
		t.Fatalf("ws1 authoring: %+v", got)
	}
	got = Resolve(user, cluster, "ws1", string(v1.TrainScope))
	if got.RuntimeSeconds != 7200 {
		t.Fatalf("ws1 train falls back to the workspace qos: %+v", got)
	}
	got = Resolve(user, nil, "ws2", string(v1.AuthoringScope))
	if got != (Limits{}) {
		t.Fatalf("a user-wide value does not apply: %+v", got)
	}
	got = Resolve(user, cluster, "c1", "PyTorchJob")
	if got.RuntimeSeconds != 0 {
		t.Fatalf("a workload kind is not a timeout key: %+v", got)
	}
}

func TestCeilingUsesOnlyTheWorkspaceQos(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	namedDefault := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1.QosSpec{
			MaxResources: &v1.ResourceCap{GPU: "1"},
			MaxRuntime:   map[string]int{string(v1.TrainScope): 600},
		},
	}
	workspace := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec:       v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(namedDefault, workspace).Build()

	got, err := Ceiling(context.Background(), c, "", "ws2", string(v1.TrainScope))
	if err != nil || got != (Limits{}) {
		t.Fatalf("a workspace without qos has no ceiling: %+v %v", got, err)
	}
	got, err = Ceiling(context.Background(), c, "", "ws1", string(v1.TrainScope))
	if err != nil || got != (Limits{GPU: "8"}) {
		t.Fatalf("ws1 uses its own qos only: %+v %v", got, err)
	}
	got, err = Ceiling(context.Background(), c, "", "default", string(v1.TrainScope))
	if err != nil || got != (Limits{GPU: "1", RuntimeSeconds: 600}) {
		t.Fatalf("a qos named default applies only to that workspace: %+v %v", got, err)
	}
}

func TestQuotaReasonNamesTheExceededDimension(t *testing.T) {
	used := corev1.ResourceList{common.AmdGpu: resource.MustParse("6")}
	ask := corev1.ResourceList{common.AmdGpu: resource.MustParse("4")}
	reason, err := QuotaReason("alice", "c1", used, ask, Limits{GPU: "8"})
	if err != nil {
		t.Fatal(err)
	}
	if reason == "" || !strings.Contains(reason, "gpu") || !strings.Contains(reason, "alice") {
		t.Fatalf("reason: %q", reason)
	}
	reason, err = QuotaReason("alice", "c1", nil, corev1.ResourceList{common.AmdGpu: resource.MustParse("16")}, Limits{GPU: "8"})
	if err != nil || reason == "" {
		t.Fatalf("a request above the ceiling must pending, reason %q err %v", reason, err)
	}
	reason, err = QuotaReason("alice", "c1", used, ask, Limits{GPU: "16"})
	if err != nil || reason != "" {
		t.Fatalf("within the ceiling: %q %v", reason, err)
	}
}

func TestIsUserQuotaReasonAndResourceGrew(t *testing.T) {
	if !IsUserQuotaReason(UserQuotaReasonPrefix+": gpu") || !IsUserQuotaReason(UserQuotaCheckFailedPrefix+": bad") {
		t.Fatal("quota reasons must be recognized")
	}
	if IsUserQuotaReason("insufficient resources") {
		t.Fatal("a capacity reason is not a user quota reason")
	}
	prev := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
		common.AmdGpu:         resource.MustParse("1"),
	}
	cpu, memory, gpu := ResourceGrew(nil, prev)
	if !cpu || !memory || !gpu {
		t.Fatalf("growing from empty: %v %v %v", cpu, memory, gpu)
	}
	same := prev.DeepCopy()
	cpu, memory, gpu = ResourceGrew(prev, same)
	if cpu || memory || gpu {
		t.Fatalf("an unchanged list does not grow: %v %v %v", cpu, memory, gpu)
	}
	_, err := Exceeded("alice", "c1", nil, nil, Limits{CPU: "nope"}, true, false, false)
	if err == nil {
		t.Fatal("a limit that is not a quantity must fail")
	}
}

func TestCeilingIgnoresAMissingUser(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	workspace := &v1.Qos{
		ObjectMeta: metav1.ObjectMeta{Name: "ws1"},
		Spec:       v1.QosSpec{MaxResources: &v1.ResourceCap{CPU: "4"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(workspace).Build()
	got, err := Ceiling(context.Background(), c, "missing-user", "ws1", string(v1.TrainScope))
	if err != nil || got.CPU != "4" {
		t.Fatalf("a missing user leaves the workspace ceiling: %+v %v", got, err)
	}
	got, err = Ceiling(context.Background(), c, "", "", string(v1.TrainScope))
	if err != nil || got != (Limits{}) {
		t.Fatalf("no workspace has no ceiling: %+v %v", got, err)
	}
}

// teamUser returns a user that the identity service recorded as a member of the teams.
func teamUser(teams string) *v1.User {
	user := &v1.User{}
	v1.SetAnnotation(user, v1.ScimTeamsAnnotation, teams)
	return user
}

// useIdentityTeams switches on external auth with SCIM for one test.
func useIdentityTeams(t *testing.T, mode, scim string) {
	commonconfig.SetValue("auth.mode", mode)
	commonconfig.SetValue("auth.scim.enabled", scim)
	t.Cleanup(func() {
		commonconfig.UnsetValue("auth.mode")
		commonconfig.UnsetValue("auth.scim.enabled")
	})
}

func teamWorkspaceQos() *v1.Qos {
	return &v1.Qos{Spec: v1.QosSpec{
		MaxResources: &v1.ResourceCap{GPU: "8", CPU: "64"},
		MaxRuntime:   map[string]int{string(v1.TrainScope): 7200},
		Teams: map[string]v1.TeamQosScope{
			"a": {MaxResources: &v1.ResourceCap{GPU: "4"}, MaxRuntime: map[string]int{string(v1.TrainScope): 3600}},
			"b": {MaxResources: &v1.ResourceCap{GPU: "2", Memory: "32Gi"}, MaxRuntime: map[string]int{string(v1.TrainScope): 1800}},
			"c": {MaxResources: &v1.ResourceCap{GPU: "16"}},
		},
	}}
}

func TestResolveAppliesTheStrictestTeam(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	scope := string(v1.TrainScope)

	got := Resolve(teamUser(`["a","b"]`), teamWorkspaceQos(), "ws1", scope)
	if got.GPU != "2" || got.CPU != "64" || got.Memory != "32Gi" || got.RuntimeSeconds != 1800 {
		t.Fatalf("strictest team value per field: %+v", got)
	}
	got = Resolve(teamUser(`["a"]`), teamWorkspaceQos(), "ws1", scope)
	if got.GPU != "4" || got.RuntimeSeconds != 3600 {
		t.Fatalf("one team: %+v", got)
	}
	got = Resolve(teamUser(`["c"]`), teamWorkspaceQos(), "ws1", scope)
	if got.GPU != "16" || got.RuntimeSeconds != 7200 {
		t.Fatalf("a team without a timeout falls back to the workspace: %+v", got)
	}
}

func TestResolveUserOverridesTeam(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	user := teamUser(`["a","b"]`)
	user.Spec.Qos = &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{GPU: "6"}},
	}}
	got := Resolve(user, teamWorkspaceQos(), "ws1", string(v1.TrainScope))
	if got.GPU != "6" || got.Memory != "32Gi" {
		t.Fatalf("a user value wins over teams, other fields still use teams: %+v", got)
	}
}

func TestResolveTeamNeedsRecordedIdentity(t *testing.T) {
	scope := string(v1.TrainScope)
	workspaceOnly := Limits{CPU: "64", GPU: "8", RuntimeSeconds: 7200}

	useIdentityTeams(t, "builtin", "true")
	if got := Resolve(teamUser(`["a"]`), teamWorkspaceQos(), "ws1", scope); got != workspaceOnly {
		t.Fatalf("builtin auth ignores teams: %+v", got)
	}
	useIdentityTeams(t, "external", "false")
	if got := Resolve(teamUser(`["a"]`), teamWorkspaceQos(), "ws1", scope); got != workspaceOnly {
		t.Fatalf("SCIM off ignores teams: %+v", got)
	}

	useIdentityTeams(t, "external", "true")
	for name, user := range map[string]*v1.User{
		"nil user":        nil,
		"no record":       {},
		"unreadable":      teamUser(`not-json`),
		"other team":      teamUser(`["z"]`),
		"empty team list": teamUser(`[]`),
	} {
		if got := Resolve(user, teamWorkspaceQos(), "ws1", scope); got != workspaceOnly {
			t.Fatalf("%s: %+v", name, got)
		}
	}
}

func TestResolveTeamIsPerWorkspace(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	other := &v1.Qos{Spec: v1.QosSpec{MaxResources: &v1.ResourceCap{GPU: "8"}}}
	got := Resolve(teamUser(`["a","b"]`), other, "ws2", string(v1.TrainScope))
	if got != (Limits{GPU: "8"}) {
		t.Fatalf("a team entry of one workspace does not apply to another: %+v", got)
	}
}

func TestResolveInvalidTeamQuantityIsKept(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	qos := &v1.Qos{Spec: v1.QosSpec{Teams: map[string]v1.TeamQosScope{
		"a": {MaxResources: &v1.ResourceCap{GPU: "bad"}},
	}}}
	got := Resolve(teamUser(`["a"]`), qos, "ws1", string(v1.TrainScope))
	if got.GPU != "bad" {
		t.Fatalf("an invalid quantity stays visible to the check: %+v", got)
	}
}

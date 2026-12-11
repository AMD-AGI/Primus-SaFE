/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package qos

import (
	"context"
	"slices"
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
		Teams: map[string]v1.TeamQosScope{
			"a": {MaxResources: &v1.ResourceCap{GPU: "4"}},
			"b": {MaxResources: &v1.ResourceCap{GPU: "2", Memory: "32Gi"}},
			"c": {},
		},
	}}
}

func teamByName(teams []TeamLimit, name string) (TeamLimit, bool) {
	for _, team := range teams {
		if team.Team == name {
			return team, true
		}
	}
	return TeamLimit{}, false
}

func TestResolveIgnoresTeamTotals(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	got := Resolve(teamUser(`["a","b"]`), teamWorkspaceQos(), "ws1", string(v1.TrainScope))
	if got != (Limits{CPU: "64", GPU: "8"}) {
		t.Fatalf("a team total is not a per-user ceiling: %+v", got)
	}
}

func TestResolveTeamsReturnsEveryTeamOfTheUser(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	teams := ResolveTeams(teamUser(`["a","b","c","z"]`), teamWorkspaceQos(), "ws1")
	if len(teams) != 2 {
		t.Fatalf("only teams with a total apply: %+v", teams)
	}
	if a, ok := teamByName(teams, "a"); !ok || a.GPU != "4" || a.CPU != "" || a.Memory != "" {
		t.Fatalf("team a: %+v", a)
	}
	if b, ok := teamByName(teams, "b"); !ok || b.GPU != "2" || b.Memory != "32Gi" {
		t.Fatalf("team b: %+v", b)
	}
}

func TestResolveTeamsYieldsToTheUsersOwnCeiling(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	user := teamUser(`["a","b"]`)
	user.Spec.Qos = &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{GPU: "6"}},
	}}
	teams := ResolveTeams(user, teamWorkspaceQos(), "ws1")
	if len(teams) != 1 {
		t.Fatalf("a team with only a gpu total is skipped for a user with an own gpu ceiling: %+v", teams)
	}
	if b, ok := teamByName(teams, "b"); !ok || b.GPU != "" || b.Memory != "32Gi" {
		t.Fatalf("the memory total of team b still applies: %+v", b)
	}
}

func TestResolveTeamsNeedsRecordedIdentity(t *testing.T) {
	useIdentityTeams(t, "builtin", "true")
	if got := ResolveTeams(teamUser(`["a"]`), teamWorkspaceQos(), "ws1"); got != nil {
		t.Fatalf("builtin auth ignores teams: %+v", got)
	}
	useIdentityTeams(t, "external", "false")
	if got := ResolveTeams(teamUser(`["a"]`), teamWorkspaceQos(), "ws1"); got != nil {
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
		if got := ResolveTeams(user, teamWorkspaceQos(), "ws1"); got != nil {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	if got := ResolveTeams(teamUser(`["a"]`), nil, "ws1"); got != nil {
		t.Fatalf("no qos: %+v", got)
	}
}

func TestResolveTeamsInvalidQuantityIsKept(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	qos := &v1.Qos{Spec: v1.QosSpec{Teams: map[string]v1.TeamQosScope{
		"a": {MaxResources: &v1.ResourceCap{GPU: "bad"}},
	}}}
	teams := ResolveTeams(teamUser(`["a"]`), qos, "ws1")
	if len(teams) != 1 || teams[0].GPU != "bad" {
		t.Fatalf("an invalid quantity stays visible to the check: %+v", teams)
	}
}

func TestFillMembersListsTheMembersOfEachTeam(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	member := func(name, teams string) *v1.User {
		user := teamUser(teams)
		user.Name = name
		return user
	}
	qos := teamWorkspaceQos()
	qos.Name = "ws1"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(qos,
		member("alice", `["a","b"]`), member("bob", `["a"]`), member("carol", `["b"]`), member("dave", `["z"]`),
	).Build()

	teams := ResolveTeams(member("alice", `["a","b"]`), qos, "ws1")
	if err := FillMembers(context.Background(), c, "alice", teams); err != nil {
		t.Fatal(err)
	}
	a, _ := teamByName(teams, "a")
	b, _ := teamByName(teams, "b")
	if !slices.Equal(a.Members, []string{"alice", "bob"}) || !slices.Equal(b.Members, []string{"alice", "carol"}) {
		t.Fatalf("members: a=%v b=%v", a.Members, b.Members)
	}
}

func usageOf(byUser map[string]string) UsageFunc {
	return func(users []string) (corev1.ResourceList, error) {
		total := resource.MustParse("0")
		for _, user := range users {
			if value, ok := byUser[user]; ok {
				total.Add(resource.MustParse(value))
			}
		}
		return corev1.ResourceList{common.AmdGpu: total}, nil
	}
}

func TestCheckQuotaSumsTheTeamMembers(t *testing.T) {
	request := corev1.ResourceList{common.AmdGpu: resource.MustParse("2")}
	teams := []TeamLimit{{Team: "a", GPU: "8", Members: []string{"alice", "bob"}}}
	usage := usageOf(map[string]string{"alice": "1", "bob": "5"})

	reason, err := CheckQuota("alice", "ws1", request, Quota{Teams: teams}, usage, true, true, true)
	if err != nil || reason != "" {
		t.Fatalf("6 used + 2 fits a total of 8: %q %v", reason, err)
	}
	usage = usageOf(map[string]string{"alice": "1", "bob": "6"})
	reason, err = CheckQuota("alice", "ws1", request, Quota{Teams: teams}, usage, true, true, true)
	if err != nil || !strings.HasPrefix(reason, UserQuotaReasonPrefix) || !strings.Contains(reason, "team a") {
		t.Fatalf("7 used + 2 passes a total of 8: %q %v", reason, err)
	}
	if reason, err = CheckQuota("alice", "ws1", request, Quota{Teams: teams}, usage, true, true, false); err != nil || reason != "" {
		t.Fatalf("an unchecked dimension is not held: %q %v", reason, err)
	}
}

func TestCheckQuotaHoldsOnEitherCeiling(t *testing.T) {
	request := corev1.ResourceList{common.AmdGpu: resource.MustParse("2")}
	usage := usageOf(map[string]string{"alice": "3", "bob": "1"})

	reason, err := CheckQuota("alice", "ws1", request, Quota{
		Users: []Limits{{GPU: "4"}},
		Teams: []TeamLimit{{Team: "a", GPU: "100", Members: []string{"alice", "bob"}}},
	}, usage, true, true, true)
	if err != nil || !strings.Contains(reason, "user alice") {
		t.Fatalf("the per-user ceiling holds while the team has room: %q %v", reason, err)
	}
	reason, err = CheckQuota("alice", "ws1", request, Quota{
		Users: []Limits{{GPU: "100"}},
		Teams: []TeamLimit{{Team: "a", GPU: "5", Members: []string{"alice", "bob"}}},
	}, usage, true, true, true)
	if err != nil || !strings.Contains(reason, "team a") {
		t.Fatalf("the team total holds while the user has room: %q %v", reason, err)
	}
	reason, err = CheckQuota("alice", "ws1", request, Quota{
		Users: []Limits{{GPU: "100"}},
		Teams: []TeamLimit{{Team: "a", GPU: "100", Members: []string{"alice", "bob"}}},
	}, usage, true, true, true)
	if err != nil || reason != "" {
		t.Fatalf("both have room: %q %v", reason, err)
	}
	if _, err = CheckQuota("alice", "ws1", request, Quota{
		Users: []Limits{{}},
		Teams: []TeamLimit{{Team: "a", GPU: "bad", Members: []string{"alice"}}},
	}, usage, true, true, true); err == nil {
		t.Fatal("an invalid team quantity must fail the check")
	}
}

func TestCheckQuotaPassesOnAnyOneOfCeiling(t *testing.T) {
	request := corev1.ResourceList{common.AmdGpu: resource.MustParse("4")}
	usage := usageOf(map[string]string{"alice": "20", "bob": "40"})
	q := Quota{
		Users: []Limits{{GPU: "16"}},
		Teams: []TeamLimit{{Team: "a", GPU: "64", Members: []string{"alice", "bob"}}},
		OneOf: []Limits{{GPU: "8"}, {GPU: "32"}},
	}
	if reason, err := CheckQuota("alice", "ws1", request, q, usage, true, true, true); err != nil || reason != "" {
		t.Fatalf("fitting 32 passes the user ceiling and the team total: %q %v", reason, err)
	}
	q.OneOf = []Limits{{GPU: "8"}}
	reason, err := CheckQuota("alice", "ws1", request, q, usage, true, true, true)
	if err != nil || !strings.Contains(reason, "user alice") || !strings.Contains(reason, "limit 16") {
		t.Fatalf("fitting no oneOf ceiling checks the others: %q %v", reason, err)
	}
	q = Quota{Users: []Limits{{GPU: "16"}}, OneOf: []Limits{{GPU: v1.NoLimitStr}}}
	if reason, err := CheckQuota("alice", "ws1", request, q, usage, true, true, true); err != nil || reason != "" {
		t.Fatalf("-1 always passes: %q %v", reason, err)
	}
}

func TestLegacyQuota(t *testing.T) {
	useIdentityTeams(t, "external", "true")
	if q := LegacyQuota(nil, nil, "ws1"); !q.Empty() || HasLegacyQuota(nil, nil, "ws1") {
		t.Fatalf("no qos: %+v", q)
	}
	q := LegacyQuota(teamUser(`["a"]`), teamWorkspaceQos(), "ws1")
	if len(q.Users) != 1 || q.Users[0] != (Limits{CPU: "64", GPU: "8"}) || len(q.Teams) != 1 || len(q.OneOf) != 0 {
		t.Fatalf("legacy quota: %+v", q)
	}
	if !HasLegacyQuota(nil, &v1.Qos{Spec: v1.QosSpec{Teams: map[string]v1.TeamQosScope{"a": {}}}}, "ws1") {
		t.Fatal("a team total is a legacy quota")
	}
	runtimeOnly := &v1.Qos{Spec: v1.QosSpec{MaxRuntime: map[string]int{string(v1.TrainScope): 600}}}
	if HasLegacyQuota(nil, runtimeOnly, "ws1") {
		t.Fatal("a timeout ceiling alone is not a quota")
	}
	user := &v1.User{Spec: v1.UserSpec{Qos: &v1.UserQos{Workspaces: map[string]v1.UserQosScope{
		"ws1": {MaxResources: &v1.ResourceCap{GPU: "2"}},
	}}}}
	if !HasLegacyQuota(user, nil, "ws1") || HasLegacyQuota(user, nil, "ws2") {
		t.Fatal("an own ceiling is a legacy quota of its workspace only")
	}
}

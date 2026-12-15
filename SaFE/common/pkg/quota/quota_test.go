/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package quota

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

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

func TestRecordedTeamsNeedRecordedIdentity(t *testing.T) {
	useIdentityTeams(t, "builtin", "true")
	if got := RecordedTeams(teamUser(`["a"]`)); got != nil {
		t.Fatalf("builtin auth ignores teams: %+v", got)
	}
	useIdentityTeams(t, "external", "false")
	if got := RecordedTeams(teamUser(`["a"]`)); got != nil {
		t.Fatalf("SCIM off ignores teams: %+v", got)
	}

	useIdentityTeams(t, "external", "true")
	for name, user := range map[string]*v1.User{
		"nil user":   nil,
		"no record":  {},
		"unreadable": teamUser(`not-json`),
	} {
		if got := RecordedTeams(user); got != nil {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	if got := RecordedTeams(teamUser(`["a","b"]`)); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("recorded teams: %+v", got)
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
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		member("alice", `["a","b"]`), member("bob", `["a"]`), member("carol", `["b"]`), member("dave", `["z"]`),
	).Build()

	teams := []TeamLimit{{Team: "a", GPU: "4"}, {Team: "b", GPU: "2"}}
	if err := FillMembers(context.Background(), c, "alice", teams); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(teams[0].Members, []string{"alice", "bob"}) || !slices.Equal(teams[1].Members, []string{"alice", "carol"}) {
		t.Fatalf("members: a=%v b=%v", teams[0].Members, teams[1].Members)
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

	reason, err := CheckQuota("alice", "ws1", request, Limits{}, teams, usage, true, true, true)
	if err != nil || reason != "" {
		t.Fatalf("6 used + 2 fits a total of 8: %q %v", reason, err)
	}
	usage = usageOf(map[string]string{"alice": "1", "bob": "6"})
	reason, err = CheckQuota("alice", "ws1", request, Limits{}, teams, usage, true, true, true)
	if err != nil || !strings.HasPrefix(reason, UserQuotaReasonPrefix) || !strings.Contains(reason, "team a") {
		t.Fatalf("7 used + 2 passes a total of 8: %q %v", reason, err)
	}
	if reason, err = CheckQuota("alice", "ws1", request, Limits{}, teams, usage, true, true, false); err != nil || reason != "" {
		t.Fatalf("an unchecked dimension is not held: %q %v", reason, err)
	}
}

func TestCheckQuotaHoldsOnEitherCeiling(t *testing.T) {
	request := corev1.ResourceList{common.AmdGpu: resource.MustParse("2")}
	usage := usageOf(map[string]string{"alice": "3", "bob": "1"})

	reason, err := CheckQuota("alice", "ws1", request, Limits{GPU: "4"},
		[]TeamLimit{{Team: "a", GPU: "100", Members: []string{"alice", "bob"}}}, usage, true, true, true)
	if err != nil || !strings.Contains(reason, "user alice") {
		t.Fatalf("the per-user ceiling holds while the team has room: %q %v", reason, err)
	}
	reason, err = CheckQuota("alice", "ws1", request, Limits{GPU: "100"},
		[]TeamLimit{{Team: "a", GPU: "5", Members: []string{"alice", "bob"}}}, usage, true, true, true)
	if err != nil || !strings.Contains(reason, "team a") {
		t.Fatalf("the team total holds while the user has room: %q %v", reason, err)
	}
	reason, err = CheckQuota("alice", "ws1", request, Limits{GPU: "100"},
		[]TeamLimit{{Team: "a", GPU: "100", Members: []string{"alice", "bob"}}}, usage, true, true, true)
	if err != nil || reason != "" {
		t.Fatalf("both have room: %q %v", reason, err)
	}
	if _, err = CheckQuota("alice", "ws1", request, Limits{},
		[]TeamLimit{{Team: "a", GPU: "bad", Members: []string{"alice"}}}, usage, true, true, true); err == nil {
		t.Fatal("an invalid team quantity must fail the check")
	}
}

func TestAdmissionBeforeOrder(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	item := func(name string, priority int, offset time.Duration, deps ...string) *v1.Workload {
		w := &v1.Workload{
			ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(base.Add(offset))},
			Spec:       v1.WorkloadSpec{Priority: priority, Dependencies: deps},
		}
		return w
	}
	ended := func(w *v1.Workload, deps ...string) *v1.Workload {
		for _, dep := range deps {
			w.SetDependenciesPhase(dep, v1.WorkloadSucceeded)
		}
		return w
	}

	cases := []struct {
		name string
		a, b *v1.Workload
		want bool
	}{
		{"higher priority goes first", item("a", 2, time.Minute), item("b", 1, 0), true},
		{"lower priority goes after", item("a", 1, 0), item("b", 2, time.Minute), false},
		{"same priority keeps the earlier time", item("a", 1, 0), item("b", 1, time.Minute), true},
		{"same priority and time keeps the name", item("a", 1, 0), item("b", 1, 0), true},
		{"unfinished dependencies go after a higher priority", item("a", 1, 0), item("b", 2, time.Minute, "a"), true},
		{"unfinished dependencies lose to a lower priority", item("a", 2, time.Minute, "x"), item("b", 1, 0), false},
		{"ended dependencies count as ready", ended(item("a", 2, time.Minute, "x"), "x"), item("b", 1, 0), true},
		{"nil never goes first", nil, item("b", 1, 0), false},
	}
	for _, tc := range cases {
		if got := AdmissionBefore(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

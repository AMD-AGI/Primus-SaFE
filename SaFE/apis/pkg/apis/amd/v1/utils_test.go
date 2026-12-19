/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestParseMigrateAction(t *testing.T) {
	cases := []struct {
		name       string
		action     string
		wantTarget string
		wantOk     bool
	}{
		{name: "migrate with target", action: BuildMigrateAction("ws-b"), wantTarget: "ws-b", wantOk: true},
		{name: "migrate without target", action: NodeActionMigrate + ":", wantOk: false},
		{name: "bare verb is not a migration", action: NodeActionMigrate, wantOk: false},
		{name: "add", action: NodeActionAdd, wantOk: false},
		{name: "remove", action: NodeActionRemove, wantOk: false},
		{name: "empty", action: "", wantOk: false},
		{name: "target keeps everything after the separator", action: "migrate:ws:b", wantTarget: "ws:b", wantOk: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, ok := ParseMigrateAction(tc.action)
			if ok != tc.wantOk || target != tc.wantTarget {
				t.Fatalf("ParseMigrateAction(%q) = (%q, %v), want (%q, %v)",
					tc.action, target, ok, tc.wantTarget, tc.wantOk)
			}
		})
	}
}

func TestBuildMigrateActionRoundTrip(t *testing.T) {
	target, ok := ParseMigrateAction(BuildMigrateAction("ws-target"))
	if !ok || target != "ws-target" {
		t.Fatalf("round trip = (%q, %v), want (ws-target, true)", target, ok)
	}
}

func TestNodeMigrateInfoRoundTrip(t *testing.T) {
	start := &metav1.Time{Time: time.Now().UTC().Truncate(time.Second)}
	node := &Node{}
	if !SetNodeMigrateInfo(node, &NodeMigrateInfo{From: "ws-a", Target: "ws-b", StartTime: start}) {
		t.Fatal("SetNodeMigrateInfo reported no change on an empty node")
	}
	info := GetNodeMigrateInfo(node)
	if info == nil {
		t.Fatal("GetNodeMigrateInfo returned nil for a node just marked as migrating")
	}
	if info.From != "ws-a" || info.Target != "ws-b" {
		t.Fatalf("info = %+v, want from ws-a to ws-b", info)
	}
	if info.StartTime == nil || !info.StartTime.Time.Equal(start.Time) {
		t.Fatalf("start time = %v, want %v", info.StartTime, start)
	}
	if SetNodeMigrateInfo(node, &NodeMigrateInfo{From: "ws-a", Target: "ws-b", StartTime: start}) {
		t.Fatal("SetNodeMigrateInfo reported a change when rewriting the same migration")
	}
}

func TestGetNodeMigrateInfoRejectsUnusableValues(t *testing.T) {
	cases := []struct {
		name string
		val  string
	}{
		{name: "absent", val: ""},
		{name: "not json", val: "ws-b"},
		{name: "no target", val: `{"from":"ws-a"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := &Node{}
			if tc.val != "" {
				SetAnnotation(node, NodeMigrateAnnotation, tc.val)
			}
			if info := GetNodeMigrateInfo(node); info != nil {
				t.Fatalf("GetNodeMigrateInfo(%q) = %+v, want nil", tc.val, info)
			}
		})
	}
}

func TestFitExternalBookingNameKeepsPairWithinLimit(t *testing.T) {
	ns := "very-long-workspace-name-for-booking"
	base := "pr-0123456789abcdef-1-1"
	fitted, err := FitExternalBookingName(ns, base)
	if err != nil {
		t.Fatalf("FitExternalBookingName: %v", err)
	}
	if len(ns)+1+len(fitted) > ExternalBookingKeyMaxLen {
		t.Fatalf("booking key %q.%q length %d exceeds %d",
			ns, fitted, len(ns)+1+len(fitted), ExternalBookingKeyMaxLen)
	}
	short, err := FitExternalBookingName("ws", "pr-short-1-1")
	if err != nil || short != "pr-short-1-1" {
		t.Fatalf("short names must stay unchanged, got %q err=%v", short, err)
	}
	longNS := strings.Repeat("n", ExternalBookingKeyMaxLen)
	if _, err := FitExternalBookingName(longNS, "pr-1"); err == nil {
		t.Fatal("namespace that fills the booking key must error")
	}
	// maxName==17 (ns len 45) used to panic on digest[:17] with a 16-char digest.
	ns45 := strings.Repeat("n", 45)
	fitted, err = FitExternalBookingName(ns45, "pr-0123456789abcdef-1-1-longer-than-seventeen")
	if err != nil {
		t.Fatalf("ns len 45: %v", err)
	}
	if len(ns45)+1+len(fitted) > ExternalBookingKeyMaxLen {
		t.Fatalf("ns45 booking key too long: %q.%q", ns45, fitted)
	}
}

func TestExternalLeaseEndFromLabels(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   int64
		wantOk bool
	}{
		{name: "current", labels: map[string]string{ExternalLeaseEndLabel: "1700000000"}, want: 1700000000, wantOk: true},
		{name: "legacy", labels: map[string]string{ExternalLeaseEndLabelLegacy: "1700000000"}, want: 1700000000, wantOk: true},
		{name: "current before legacy", labels: map[string]string{
			ExternalLeaseEndLabel: "1700000000", ExternalLeaseEndLabelLegacy: "1600000000"}, want: 1700000000, wantOk: true},
		{name: "empty current falls back", labels: map[string]string{
			ExternalLeaseEndLabel: "", ExternalLeaseEndLabelLegacy: "1600000000"}, want: 1600000000, wantOk: true},
		{name: "unparsable current does not fall back", labels: map[string]string{
			ExternalLeaseEndLabel: "soon", ExternalLeaseEndLabelLegacy: "1600000000"}},
		{name: "not an integer", labels: map[string]string{ExternalLeaseEndLabel: "1.5e9"}},
		{name: "zero", labels: map[string]string{ExternalLeaseEndLabel: "0"}},
		{name: "negative", labels: map[string]string{ExternalLeaseEndLabel: "-1"}},
		{name: "absent", labels: map[string]string{}},
		{name: "nil", labels: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			end, ok := ExternalLeaseEndFromLabels(tc.labels)
			if ok != tc.wantOk || (ok && end.Unix() != tc.want) {
				t.Fatalf("ExternalLeaseEndFromLabels(%v) = (%v, %v), want (%d, %v)",
					tc.labels, end, ok, tc.want, tc.wantOk)
			}
		})
	}
}

func TestNodeMigrationPredicates(t *testing.T) {
	node := &Node{}
	SetNodeMigrateInfo(node, &NodeMigrateInfo{From: "ws-a", Target: "ws-b"})

	if !IsNodeReleasedFor(node, "ws-a", "ws-b") {
		t.Fatal("a node released by ws-a for ws-b is not reported as such")
	}
	// Both ends have to match: the target alone would let any workspace take over a crossing
	// someone else started.
	if IsNodeReleasedFor(node, "ws-c", "ws-b") || IsNodeReleasedFor(node, "ws-a", "ws-c") {
		t.Fatal("a migration was recognised by only one of its two ends")
	}
	if IsNodeReleasedFor(&Node{}, "ws-a", "ws-b") {
		t.Fatal("a node with no migration is reported as migrating")
	}
}

func TestGetApiserverAccess(t *testing.T) {
	cluster := &Cluster{}
	if got := GetApiserverPort(cluster); got != DefaultApiserverPort {
		t.Fatalf("default port = %d", got)
	}
	if got := GetApiserverServerName(cluster); got != "" {
		t.Fatalf("default server name = %q", got)
	}
	SetAnnotation(cluster, ClusterApiserverPortAnnotation, "443")
	SetAnnotation(cluster, ClusterApiserverServerNameAnnotation, " lb-apiserver.kubernetes.local ")
	if got := GetApiserverPort(cluster); got != 443 {
		t.Fatalf("port = %d", got)
	}
	if got := GetApiserverServerName(cluster); got != "lb-apiserver.kubernetes.local" {
		t.Fatalf("server name = %q", got)
	}
	SetAnnotation(cluster, ClusterApiserverPortAnnotation, "70000")
	if got := GetApiserverPort(cluster); got != DefaultApiserverPort {
		t.Fatalf("invalid port fallback = %d", got)
	}
}

// TestReadWriteHostPaths verifies the read-write hostpath annotation is read as a JSON array of
// clean absolute paths, that any other value is an error, and that an entry is matched after
// cleaning while an unreadable annotation lists nothing.
func TestReadWriteHostPaths(t *testing.T) {
	workload := &Workload{}
	paths, err := ReadWriteHostPaths(workload)
	if err != nil || paths != nil {
		t.Fatalf("no annotation = %v, %v", paths, err)
	}
	SetAnnotation(workload, WorkloadHostPathReadWriteAnnotation, `["/shared/tickets/t1","/shared/out"]`)
	paths, err = ReadWriteHostPaths(workload)
	if err != nil || len(paths) != 2 || paths[0] != "/shared/tickets/t1" || paths[1] != "/shared/out" {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	if !IsReadWriteHostPath(workload, "/shared/tickets/t1/") || !IsReadWriteHostPath(workload, "/shared/out") {
		t.Fatalf("a listed entry is not read-write")
	}
	if IsReadWriteHostPath(workload, "/shared/tickets") || IsReadWriteHostPath(workload, "/shared/out/sub") {
		t.Fatalf("an entry that is not listed is read-write")
	}
	for _, bad := range []string{
		`/shared/out`, `"/shared/out"`, `[1]`, `["shared/out"]`, `["/shared/out/"]`,
		`["/shared/../etc"]`, `["/shared//out"]`, `[""]`, `null`, ``,
	} {
		SetAnnotation(workload, WorkloadHostPathReadWriteAnnotation, bad)
		if _, err = ReadWriteHostPaths(workload); err == nil {
			t.Fatalf("%s is accepted", bad)
		}
		if IsReadWriteHostPath(workload, "/shared/out") {
			t.Fatalf("%s lists an entry", bad)
		}
	}
}

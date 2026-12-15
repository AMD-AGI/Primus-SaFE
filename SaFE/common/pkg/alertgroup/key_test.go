/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alertgroup

import "testing"

func TestKeyByAlertCollapsesNodes(t *testing.T) {
	var keys []string
	for _, node := range []string{"node-a", "node-b", "node-c"} {
		keys = append(keys, Key(Subject{AlertName: "component-down", NodeName: node}, AlertDimension))
	}
	for _, k := range keys[1:] {
		if k != keys[0] {
			t.Fatalf("alert dimension should collapse nodes: %q != %q", k, keys[0])
		}
	}
}

func TestKeyByAlertSeparatesDefinitions(t *testing.T) {
	a := Key(Subject{AlertName: "component-down", NodeName: "n"}, AlertDimension)
	b := Key(Subject{AlertName: "gpu-ecc-error", NodeName: "n"}, AlertDimension)
	if a == b {
		t.Fatalf("different definitions must not share a key, both %q", a)
	}
}

func TestKeyByAlertLabelSubdividesByComponent(t *testing.T) {
	rdma := Key(Subject{AlertName: "component-down", NodeName: "n1",
		Labels: map[string]string{"job": "rdma-exporter"}}, "alert:job")
	gpu := Key(Subject{AlertName: "component-down", NodeName: "n2",
		Labels: map[string]string{"job": "gpu-exporter"}}, "alert:job")
	rdma2 := Key(Subject{AlertName: "component-down", NodeName: "n3",
		Labels: map[string]string{"job": "rdma-exporter"}}, "alert:job")

	if rdma == gpu {
		t.Errorf("different components must not merge, both %q", rdma)
	}
	if rdma != rdma2 {
		t.Errorf("same component on different nodes must merge: %q != %q", rdma, rdma2)
	}
}

// A missing label groups with the other alerts missing it, rather than
// disqualifying the alert — dropping it would stop grouping it entirely.
func TestKeyByAlertKeepsAlertsMissingTheLabel(t *testing.T) {
	got := Key(Subject{AlertName: "component-down", NodeName: "n"}, "alert:job")
	if got == "" {
		t.Fatal("an alert missing the subdividing label should still get a key")
	}
	same := Key(Subject{AlertName: "component-down", NodeName: "other"}, "alert:job")
	if got != same {
		t.Errorf("alerts missing the label should share a group: %q != %q", got, same)
	}
}

func TestKeyEntityScopes(t *testing.T) {
	tests := []struct {
		name    string
		subject Subject
		groupBy string
		want    string
	}{
		{"node", Subject{NodeName: "n1"}, "node", "node/n1"},
		{"node_gpu", Subject{NodeName: "n1", Labels: map[string]string{"gpu_id": "3"}}, "node_gpu", "node/n1/gpu/3"},
		{"node_rdma", Subject{NodeName: "n1", Labels: map[string]string{"rdma_dev": "mlx5_0"}}, "node_rdma", "node/n1/rdma/mlx5_0"},
		{"workload label", Subject{Labels: map[string]string{"workload": "w1"}}, "workload", "workload/w1"},
		{"workload id fallback", Subject{WorkloadID: "w2"}, "workload", "workload/w2"},
		{"unknown scope falls back to node", Subject{NodeName: "n1"}, "banana", "node/n1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Key(tc.subject, tc.groupBy); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// An empty key is how a caller learns the alert cannot be grouped this way.
func TestKeyIsEmptyWhenDimensionMissing(t *testing.T) {
	tests := []struct {
		name    string
		subject Subject
		groupBy string
	}{
		{"no node", Subject{}, "node"},
		{"no gpu id", Subject{NodeName: "n1"}, "node_gpu"},
		{"no rdma dev", Subject{NodeName: "n1"}, "node_rdma"},
		{"no workload", Subject{NodeName: "n1"}, "workload"},
		{"no alert name", Subject{NodeName: "n1"}, AlertDimension},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Key(tc.subject, tc.groupBy); got != "" {
				t.Errorf("expected empty key, got %q", got)
			}
		})
	}
}

// Dimensions has to report exactly the labels Key separates on, since callers
// use it to decide whether a value is safe to attribute to a whole group.
func TestDimensions(t *testing.T) {
	tests := []struct {
		groupBy string
		want    []string
	}{
		{"alert", nil},
		{"alert:job", []string{"job"}},
		{"alert:namespace,pod,container", []string{"namespace", "pod", "container"}},
		{"alert: namespace , pod ", []string{"namespace", "pod"}},
		{"alert:", nil},
		{"node", []string{"node"}},
		{"node_gpu", []string{"node", "gpu_id"}},
		{"node_rdma", []string{"node", "rdma_dev"}},
		{"workload", []string{"workload"}},
		{"", []string{"node"}},
	}

	for _, tt := range tests {
		got := Dimensions(tt.groupBy)
		if len(got) != len(tt.want) {
			t.Errorf("Dimensions(%q) = %v, want %v", tt.groupBy, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("Dimensions(%q) = %v, want %v", tt.groupBy, got, tt.want)
				break
			}
		}
	}
}

// A bare "alert" group collapses every label, so nothing beyond the definition
// may be attributed to the group. Stated separately because it is the case that
// makes the drift check meaningful.
func TestDimensionsBareAlertSeparatesNoLabels(t *testing.T) {
	if got := Dimensions(AlertDimension); len(got) != 0 {
		t.Fatalf("Dimensions(%q) = %v, want none", AlertDimension, got)
	}
}

func TestIsAlertDimension(t *testing.T) {
	tests := []struct {
		groupBy string
		want    bool
	}{
		{"alert", true},
		{"alert:job", true},
		{"alert:job,component", true},
		{"node", false},
		{"node_gpu", false},
		{"", false},
		{"alerting", false}, // prefix must not match a different scope name
	}
	for _, tc := range tests {
		if got := IsAlertDimension(tc.groupBy); got != tc.want {
			t.Errorf("IsAlertDimension(%q) = %v, want %v", tc.groupBy, got, tc.want)
		}
	}
}

// The vocabulary is the point of sharing this: an unrecognised spelling must
// rank as warning so a warning threshold still admits it.
func TestSeverityRank(t *testing.T) {
	tests := []struct {
		sev  string
		want int
	}{
		{"critical", 2}, {"crit", 2}, {"fatal", 2}, {"CRITICAL", 2},
		{"warning", 1}, {"", 1}, {"something-new", 1},
		{"info", 0}, {"informational", 0},
	}
	for _, tc := range tests {
		if got := SeverityRank(tc.sev); got != tc.want {
			t.Errorf("SeverityRank(%q) = %d, want %d", tc.sev, got, tc.want)
		}
	}
}

// Empty means any, which is what makes a catch-all rule possible.
func TestNameAllowed(t *testing.T) {
	if !NameAllowed("anything", nil) {
		t.Error("an empty filter should admit any name")
	}
	if !NameAllowed("anything", []string{}) {
		t.Error("an empty slice should admit any name")
	}
	if !NameAllowed("b", []string{"a", "b"}) {
		t.Error("a listed name should be admitted")
	}
	if NameAllowed("c", []string{"a", "b"}) {
		t.Error("an unlisted name should be rejected")
	}
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"reflect"
	"testing"
)

func TestAddAncestor(t *testing.T) {
	w := &WorkloadInfo{WorkloadUID: "self"}

	w.addAncestor("")       // empty ignored
	w.addAncestor("self")   // self ignored
	w.addAncestor("parent") // added
	w.addAncestor("parent") // dup ignored
	w.addAncestor("root")   // added
	w.addAncestor("self")   // self ignored again

	want := []string{"parent", "root"}
	if !reflect.DeepEqual(w.AncestorUIDs, want) {
		t.Errorf("AncestorUIDs = %v, want %v", w.AncestorUIDs, want)
	}
}

// A PCIe BDF repeats on every node, so an address-only key made one workload
// resolve for every node's GPU in that slot. The node must scope the lookup.
func TestLookupByAddressIsNodeScoped(t *testing.T) {
	jobA := &WorkloadInfo{WorkloadUID: "uid-a"}
	jobB := &WorkloadInfo{WorkloadUID: "uid-b"}
	const bdf = "0002:00:01.0"

	c := &WorkloadCache{addressWorkloadMap: map[string]*WorkloadInfo{
		AddressKey("node-1", bdf): jobA,
		AddressKey("node-2", bdf): jobB,
	}}

	tests := []struct {
		node, address string
		want          *WorkloadInfo
	}{
		{"node-1", bdf, jobA},
		{"node-2", bdf, jobB},
		{"node-3", bdf, nil}, // same slot, unrelated node: must not match
		{"", bdf, nil},       // unknown node: refuse rather than guess
		{"node-1", "", nil},  // no address to anchor on
		{"node-1", "0002:00:02.0", nil},
	}

	for _, tt := range tests {
		if got := c.LookupByAddress(tt.node, tt.address); got != tt.want {
			t.Errorf("LookupByAddress(%q, %q) = %v, want %v",
				tt.node, tt.address, got, tt.want)
		}
	}
}

// The same BDF on two nodes must occupy two distinct keys; if it collapses to
// one, whichever node is loaded last silently owns every node's GPU.
func TestAddressKeyDistinguishesNodes(t *testing.T) {
	const bdf = "0002:00:01.0"
	if AddressKey("node-1", bdf) == AddressKey("node-2", bdf) {
		t.Fatalf("AddressKey collides across nodes for %q", bdf)
	}
}

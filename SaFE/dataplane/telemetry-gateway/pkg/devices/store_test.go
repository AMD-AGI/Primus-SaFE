/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package devices

import (
	"context"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
)

func TestUpsertDevicesReconcilesObservedTypesAfterGracePeriod(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO device (node_name, device_type, address, status, last_seen, serial)
		VALUES
			('node-a', 'gpu', 'old-gpu', 'active', NOW() - INTERVAL '10 minutes', NULL),
			('node-a', 'gpu', 'fresh-missing-gpu', 'active', NOW(), NULL),
			('node-a', 'gpu', 'current-gpu', 'inactive', NOW() - INTERVAL '10 minutes', 'serial-a'),
			('node-a', 'rdma', 'old-rdma', 'active', NOW() - INTERVAL '10 minutes', NULL),
			('old-node', 'gpu', 'relocated-gpu', 'active', NOW(), 'serial-a'),
			('old-node', 'gpu', 'unknown-serial-gpu', 'active', NOW(), 'N/A')
	`); err != nil {
		t.Fatal(err)
	}

	store := NewStore(db)
	accepted, err := store.UpsertDevices(ctx, "node-a", []Device{
		{
			NodeName:   "untrusted-node-name",
			DeviceType: "gpu",
			Address:    "current-gpu",
			Serial:     "serial-a",
		},
		{
			NodeName:   "untrusted-node-name",
			DeviceType: "gpu",
			Address:    "current-unknown-serial-gpu",
			Serial:     "N/A",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted != 2 {
		t.Fatalf("accepted = %d, want 2", accepted)
	}

	for address, want := range map[string]string{
		"old-gpu":           "inactive",
		"fresh-missing-gpu": "active",
		"current-gpu":       "active",
		"old-rdma":          "active",
	} {
		var got string
		if err := db.QueryRowContext(ctx,
			`SELECT status FROM device WHERE node_name = 'node-a' AND address = $1`,
			address,
		).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s status = %q, want %q", address, got, want)
		}
	}

	var mismatchedNodeRows int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM device WHERE node_name = 'untrusted-node-name'`,
	).Scan(&mismatchedNodeRows); err != nil {
		t.Fatal(err)
	}
	if mismatchedNodeRows != 0 {
		t.Errorf("mismatched node rows = %d, want 0", mismatchedNodeRows)
	}
	for address, want := range map[string]string{
		"relocated-gpu":      "inactive",
		"unknown-serial-gpu": "active",
	} {
		var got string
		if err := db.QueryRowContext(ctx,
			`SELECT status FROM device WHERE node_name = 'old-node' AND address = $1`,
			address,
		).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s status = %q, want %q", address, got, want)
		}
	}

	if _, err := store.UpsertDevices(ctx, "", []Device{{
		NodeName:   "node-b",
		DeviceType: "gpu",
		Address:    "node-b-gpu",
	}}); err != nil {
		t.Fatal(err)
	}
	var fallbackNodeRows int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM device WHERE node_name = 'node-b'`,
	).Scan(&fallbackNodeRows); err != nil {
		t.Fatal(err)
	}
	if fallbackNodeRows != 1 {
		t.Errorf("fallback node rows = %d, want 1", fallbackNodeRows)
	}
}

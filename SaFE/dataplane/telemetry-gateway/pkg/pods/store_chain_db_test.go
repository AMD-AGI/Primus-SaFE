/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"database/sql"
	"testing"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
)

// Each owner of a longer chain is the child of the next one, the farthest of the SaFE workload; a Pod without
// containers leaves the instance's containers NULL.
func TestEachOwnerIsTheChildOfTheNext(t *testing.T) {
	db := dbtest.Open(t)
	pod := safePod()
	pod.Spec.Containers, pod.Status.ContainerStatuses = nil, nil
	chain := Chain{Resolved: true, Owners: []Owner{
		{APIVersion: "batch/v1", Kind: "Job", Name: "train-abc-0", UID: "job-1"},
		pytorchChain().Owners[0],
	}}
	d := Derive(pod, chain, tGPU, now)
	if _, err := NewStore(db).Write(context.Background(), &d); err != nil {
		t.Fatal(err)
	}
	for uid, want := range map[string]string{"job-1": "pj-1", "pj-1": "wl-uid-1"} {
		var parent string
		if err := db.QueryRow(`SELECT parent_uid FROM workload WHERE uid = $1`, uid).Scan(&parent); err != nil || parent != want {
			t.Errorf("parent of %s = %q, %v; want %q", uid, parent, err, want)
		}
	}
	var containers sql.NullString
	if err := db.QueryRow(`SELECT containers FROM workload_instances WHERE instance_id = 'pod-1'`).Scan(&containers); err != nil || containers.Valid {
		t.Errorf("containers = %v, %v", containers, err)
	}
}

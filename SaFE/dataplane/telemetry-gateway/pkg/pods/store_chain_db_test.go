/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"database/sql"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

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

// The Pod of an EphemeralRunner workload under a runner scale set: job-manager
// makes the runner's object a child of the parent runner's, so the top of the
// owner chain is the AutoscalingRunnerSet, with the scale set's identity. The
// instance has the runner's own, by which dataplane-api tells the runner's row
// a SaFE Workload's.
func TestAnEphemeralRunnersInstanceHasItsOwnIdentity(t *testing.T) {
	db := dbtest.Open(t)
	ctx := context.Background()
	identity := func(id, uid string) map[string]string {
		return map[string]string{WorkloadIDLabel: id, WorkloadUIDLabel: uid, WorkspaceIDLabel: "team-a"}
	}
	get := &fakeMetadata{}
	get.add("EphemeralRunner", "job-runner", "er-2", ref("EphemeralRunner", "scale-runner", "er-1"), identity("job-runner", "safe-runner"))
	get.add("EphemeralRunner", "scale-runner", "er-1", ref("EphemeralRunnerSet", "scale-set-x", "ers-1"), identity("scale-set", "safe-set"))
	get.add("EphemeralRunnerSet", "scale-set-x", "ers-1", ref("AutoscalingRunnerSet", "scale-set", "ars-1"), identity("scale-set", "safe-set"))
	labels := identity("scale-set", "safe-set")
	labels["app"] = "runners"
	get.add("AutoscalingRunnerSet", "scale-set", "ars-1", nil, labels)
	pod := podOwnedBy(ref("EphemeralRunner", "job-runner", "er-2"))
	pod.Labels = identity("job-runner", "safe-runner")
	pod.Status.Phase = corev1.PodRunning

	chain := NewOwnerResolver(get, time.Minute).Resolve(ctx, pod)
	if !chain.Resolved || len(chain.Owners) != 4 || chain.TopKind() != "AutoscalingRunnerSet" {
		t.Fatalf("chain = %+v", chain)
	}
	d := Derive(pod, chain, tGPU, now)
	if _, err := NewStore(db).Write(ctx, &d); err != nil {
		t.Fatal(err)
	}

	var id, workspace, app string
	if err := db.QueryRow(`
		SELECT wi.labels->>'primus-safe.workload.id', wi.labels->>'primus-safe.workspace.id', wi.labels->>'app'
		FROM workload w
		JOIN workload_instance_reference r ON r.workload_uid = w.uid
		JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE w.uid = 'safe-runner' AND wi.labels->>'primus-safe.workload.uid' = w.uid`).Scan(&id, &workspace, &app); err != nil {
		t.Fatalf("the runner's row has no instance with its uid: %v", err)
	}
	if id != "job-runner" || workspace != "team-a" || app != "runners" {
		t.Errorf("instance labels: id %q, workspace %q, app %q; want the runner's identity and the top owner's app", id, workspace, app)
	}
}

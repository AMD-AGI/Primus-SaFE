/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"
)

func seed(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// A Kubernetes job w-1 (with a child w-1a) runs pod-1 on node-a holding gpu-0; a Spur job 7001 runs on
// node-b with a GPU container on gpu-b0; node-c has one Slurm job and a container without a job id.
func seedFleet(t *testing.T, db *sql.DB) {
	seed(t, db,
		`INSERT INTO workload (uid, infra_type, name, namespace, user_name, kind, root_uid, parent_uid) VALUES
		   ('w-1', 'kubernetes', 'train', 'team', 'alice', 'PyTorchJob', 'w-1', ''),
		   ('w-1a', 'kubernetes', 'train-master', 'team', 'alice', 'Pod', 'w-1', 'w-1'),
		   ('spur:7001', 'spur', 'pretrain', '', 'bob', 'hyperloom', 'spur:7001', ''),
		   ('slurm:8001', 'slurm', 'eval', '', 'carol', 'batch', 'slurm:8001', '')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, parent_id, state, nodes, gpu_allocated) VALUES
		   ('pod-1', 'kubernetes', 'train-master-0', '', 'RUNNING', 'node-a', 1),
		   ('pod-done', 'kubernetes', 'train-old', '', 'SUCCEEDED', 'node-a', 1),
		   ('7001:node-b', 'spur', 'pretrain:node-b', '7001', 'RUNNING', 'node-b', 2),
		   ('8001', 'slurm', 'eval', '', 'RUNNING', 'node-c', 1)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		   ('kubernetes', 'pod-1', 'w-1'), ('kubernetes', 'pod-1', 'w-1a'), ('kubernetes', 'pod-done', 'w-1'),
		   ('spur', '7001:node-b', 'spur:7001'), ('slurm', '8001', 'slurm:8001')`,
		`INSERT INTO device (node_name, device_type, address, attributes) VALUES
		   ('node-a', 'gpu', 'gpu-0', '{"index":"0"}'),
		   ('node-b', 'gpu', 'gpu-b0', '{"index":"0"}'),
		   ('node-c', 'gpu', 'gpu-c3', '{"index":"3"}')`,
		`INSERT INTO workload_instance_device (instance_id, container_id, node_name, device_id, address, start_at)
		   SELECT 'pod-1', 'c-1', 'node-a', id, address, NOW() FROM device WHERE address = 'gpu-0'`,
		`INSERT INTO container (container_id, node_name, name, state, job_id, gpu, addresses, start_at) VALUES
		   ('d-1', 'node-b', 'pretrain', 'running', '7001', TRUE, '["gpu-b0"]', NOW()),
		   ('d-2', 'node-c', 'eval', 'running', '', TRUE, '["gpu-c3"]', NOW()),
		   ('d-3', 'node-c', 'cpu-only', 'running', '', FALSE, '[]', NOW())`,
	)
}

func TestRefreshIndexesKubernetesAndSlurmWorkloads(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, time.Hour)
	c.refresh(context.Background())

	pod := c.LookupByPodName("train-master-0")
	if pod == nil || pod.WorkloadUID != "w-1" || pod.WorkloadName != "train" || pod.User != "alice" || pod.Type != "PyTorchJob" {
		t.Fatalf("pod workload = %+v", pod)
	}
	if len(pod.AncestorUIDs) != 1 || pod.AncestorUIDs[0] != "w-1a" {
		t.Errorf("ancestors = %v, want [w-1a]", pod.AncestorUIDs)
	}
	if c.LookupByPodUID("pod-1") != pod || c.LookupByPodName("train-old") != nil {
		t.Error("pod uid lookup or a finished pod")
	}
	if c.LookupByAddress("node-a", "gpu-0") != pod || c.LookupByAddress("node-b", "gpu-0") != nil || c.LookupByAddress("", "gpu-0") != nil {
		t.Error("address lookups")
	}

	job := c.LookupByJobID("7001")
	if job == nil || job.WorkloadUID != "spur:7001" || c.LookupByJobID("") != nil {
		t.Fatalf("job 7001 = %+v", job)
	}
	if c.LookupByAddress("node-b", "gpu-b0") != job || c.LookupByNodeDevice("node-b", "0") != job {
		t.Error("the container's GPU is not the job's")
	}
	// The container data replaced the positional guess for node-b's second GPU.
	if c.LookupByNodeDevice("node-b", "1") != nil {
		t.Error("node-b kept a positional guess")
	}
	// node-c's container has no job id; the node's only Slurm job owns it.
	if eval := c.LookupByAddress("node-c", "gpu-c3"); eval == nil || eval.WorkloadUID != "slurm:8001" {
		t.Errorf("node-c container = %+v", eval)
	}
	if got := len(c.LookupByNode("node-b")); got != 1 {
		t.Errorf("node-b workloads = %d", got)
	}
	stats := c.Stats()
	if stats["pod_workload"] != 1 || stats["address_workload"] != 3 {
		t.Errorf("stats = %v", stats)
	}

	// pod-1 lets go of gpu-0; the address map follows without a full refresh.
	seed(t, db, `UPDATE workload_instance_device SET end_at = NOW()`)
	c.ReloadAddressMappings(context.Background())
	if c.LookupByAddress("node-a", "gpu-0") != nil || c.LookupByAddress("node-b", "gpu-b0") != job {
		t.Error("ReloadAddressMappings")
	}
}

// Every attribution path carries the SaFE id and workspace of a workload SaFE
// dispatched, and neither for any other: a Pod's from the identity labels on its
// instance (the workspace falling back to the Pod's namespace), a workload a
// binding names from its newest SaFE instance, else from the row SaFE pushed.
func TestEveryPathCarriesTheSaFEIdAndWorkspace(t *testing.T) {
	db := scratchInstanceDB(t)
	seed(t, db,
		`INSERT INTO workload (uid, infra_type, name, namespace, kind, root_uid, origin) VALUES
		   ('safe-1', 'kubernetes', 'train-a', 'ws-a', 'Workload', 'safe-1', 'primus-safe'),
		   ('pj-1', 'kubernetes', 'train-a', 'ws-a', 'PyTorchJob', 'safe-1', ''),
		   ('safe-2', 'kubernetes', 'train-b', 'ws-b', 'Workload', 'safe-2', 'primus-safe'),
		   ('safe-3', 'kubernetes', 'train-c', 'ws-c', 'Workload', 'safe-3', 'primus-safe'),
		   ('dep-1', 'kubernetes', 'web', 'apps', 'Deployment', 'dep-1', '')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, nodes, labels, updated_at) VALUES
		   ('pod-a', 'kubernetes', 'train-a-0', 'ws-a', 'RUNNING', 'node-a',
		    '{"primus-safe.workload.id":"train-a","primus-safe.workspace.id":"ws-a-label"}', NOW()),
		   ('pod-b-old', 'kubernetes', 'train-b-0', 'ws-b', 'COMPLETED', 'node-b', '{"primus-safe.workload.id":"train-b-old"}', NOW() - INTERVAL '1 hour'),
		   ('pod-b', 'kubernetes', 'train-b-0', 'ws-b', 'RUNNING', 'node-b', '{"primus-safe.workload.id":"train-b"}', NOW()),
		   ('pod-web', 'kubernetes', 'web-0', 'apps', 'RUNNING', 'node-c', '{"app":"web"}', NOW())`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		   ('kubernetes', 'pod-a', 'safe-1'), ('kubernetes', 'pod-a', 'pj-1'),
		   ('kubernetes', 'pod-b-old', 'safe-2'), ('kubernetes', 'pod-b', 'safe-2'),
		   ('kubernetes', 'pod-web', 'dep-1')`,
	)
	c := NewWorkloadCache(db, time.Hour)
	c.refresh(context.Background())
	for pod, want := range map[string][2]string{
		"pod-a":   {"train-a", "ws-a-label"},
		"pod-b":   {"train-b", "ws-b"},
		"pod-web": {"", ""},
	} {
		info := c.LookupByPodUID(pod)
		if info == nil || info.WorkloadID != want[0] || info.Workspace != want[1] {
			t.Errorf("%s = %+v, want SaFE id %q and workspace %q", pod, info, want[0], want[1])
		}
	}

	bound, err := c.loadBindingWorkloads(context.Background(), []string{"safe-2", "safe-3", "dep-1"})
	if err != nil {
		t.Fatal(err)
	}
	for uid, want := range map[string][2]string{
		"safe-2": {"train-b", "ws-b"},
		"safe-3": {"train-c", "ws-c"},
		"dep-1":  {"", ""},
	} {
		if info := bound[uid]; info == nil || info.WorkloadID != want[0] || info.Workspace != want[1] {
			t.Errorf("bound %s = %+v, want SaFE id %q and workspace %q", uid, info, want[0], want[1])
		}
	}
}

func TestTwoSlurmJobsOnANodeLeaveAnUnlabelledContainerAlone(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	seed(t, db,
		`INSERT INTO workload (uid, infra_type, name, root_uid) VALUES ('slurm:8002', 'slurm', 'eval-2', 'slurm:8002')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, nodes, gpu_allocated) VALUES ('8002', 'slurm', 'eval-2', 'RUNNING', 'node-c', 1)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('slurm', '8002', 'slurm:8002')`,
	)
	c := NewWorkloadCache(db, time.Hour)
	c.refresh(context.Background())
	if got := c.LookupByAddress("node-c", "gpu-c3"); got != nil {
		t.Errorf("an ambiguous container went to %+v", got)
	}
}

func TestAFailedQueryKeepsTheLastMaps(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, time.Hour)
	c.refresh(context.Background())
	pod := c.LookupByPodUID("pod-1")
	if pod == nil || c.LookupByAddress("node-a", "gpu-0") != pod {
		t.Fatal("the first refresh did not index pod-1")
	}

	seed(t, db, `ALTER TABLE workload_instance_device RENAME TO workload_instance_device_away`)
	c.refresh(context.Background())
	c.ReloadAddressMappings(context.Background())
	if c.LookupByPodUID("pod-1") != pod || c.LookupByAddress("node-a", "gpu-0") != pod {
		t.Error("a failed query emptied the maps")
	}

	seed(t, db, `ALTER TABLE workload_instance_device_away RENAME TO workload_instance_device`,
		`ALTER TABLE workload_instances RENAME TO workload_instances_away`)
	c.refresh(context.Background())
	if c.LookupByPodUID("pod-1") != pod || c.LookupByJobID("7001") == nil {
		t.Error("a failed instance query emptied the maps")
	}
}

func TestAddressReloadRequestsShareReloads(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, time.Hour)
	c.reloadDelay = 20 * time.Millisecond
	c.refresh(context.Background())
	seed(t, db, `UPDATE workload_instance_device SET end_at = NOW()`)
	for i := 0; i < 50; i++ {
		c.RequestAddressReload()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.reloadMu.Lock()
		idle := !c.reloadRunning && !c.reloadPending
		c.reloadMu.Unlock()
		if idle && c.LookupByAddress("node-a", "gpu-0") == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the requested reload never ran, or never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartRefreshesUntilCancelled(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Start(ctx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for c.LookupByPodUID("pod-1") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the cache never refreshed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// A running cache picks up a Pod on the reconcile interval and a Slurm job on the poll interval.
func TestStartReconcilesAndPolls(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, 20*time.Millisecond)
	c.SetPollInterval(10 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Start(ctx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for c.LookupByPodUID("pod-1") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the cache never refreshed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	seed(t, db,
		`INSERT INTO workload (uid, infra_type, name, root_uid) VALUES ('slurm:8002', 'slurm', 'eval-2', 'slurm:8002')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, nodes, gpu_allocated) VALUES
		   ('8002', 'slurm', 'eval-2', 'RUNNING', 'node-d', 1),
		   ('pod-2', 'kubernetes', 'train-master-1', 'RUNNING', 'node-a', 1)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		   ('slurm', '8002', 'slurm:8002'), ('kubernetes', 'pod-2', 'w-1')`,
	)
	for c.LookupByJobID("8002") == nil || c.LookupByPodUID("pod-2") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the cache never picked up the new job and Pod")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// Until Pod events flow the database is reread at the short interval; once they do, only the reconcile rereads it.
func TestStartRefreshesWhilePodEventsAreNotSynced(t *testing.T) {
	db := scratchInstanceDB(t)
	seedFleet(t, db)
	c := NewWorkloadCache(db, time.Hour)
	var synced atomic.Bool
	c.RefreshWhileUnsynced(synced.Load, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.Start(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(10 * time.Second)
	for c.LookupByPodUID("pod-1") == nil {
		if time.Now().After(deadline) {
			t.Fatal("the cache never refreshed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	addPod := func(uid string) {
		seed(t, db,
			`INSERT INTO workload_instances (instance_id, infra_type, name, state, nodes, gpu_allocated) VALUES ('`+uid+`', 'kubernetes', '`+uid+`', 'RUNNING', 'node-a', 1)`,
			`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', '`+uid+`', 'w-1')`)
	}
	addPod("pod-2")
	for c.LookupByPodUID("pod-2") == nil {
		if time.Now().After(deadline) {
			t.Fatal("unsynced, the cache was not reread")
		}
		time.Sleep(10 * time.Millisecond)
	}

	synced.Store(true)
	time.Sleep(50 * time.Millisecond)
	addPod("pod-3")
	time.Sleep(100 * time.Millisecond)
	if c.LookupByPodUID("pod-3") != nil {
		t.Error("synced, the cache was still reread at the short interval")
	}
}

func TestSplitNodes(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "",
		"node-a":           "node-a",
		"node-a, node-b,":  "node-a node-b",
		"gpu[6-8,12]":      "gpu6 gpu7 gpu8 gpu12",
		"node[01-03]":      "node01 node02 node03",
		"node[08-10]":      "node08 node09 node10",
		"a[1-2],b[5]":      "a1 a2 b5",
		"x1,y[2-3]":        "x1 y2 y3",
		"rack[1-2]-n[1-2]": "rack1-n1 rack1-n2 rack2-n1 rack2-n2",
		"gpu[3]-ib":        "gpu3-ib",
		"gpu[x-y]":         "gpu[x-y]",
		"gpu[5-2]":         "gpu[5-2]",
		"broken[1-2":       "broken[1-2",
		"broken]1[":        "broken]1[",
	} {
		got := ""
		for i, n := range splitNodes(in) {
			if i > 0 {
				got += " "
			}
			got += n
		}
		if got != want {
			t.Errorf("splitNodes(%q) = %q, want %q", in, got, want)
		}
	}
}

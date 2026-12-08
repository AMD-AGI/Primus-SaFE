/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package cache

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
)

// scratchInstanceDB is a database with the migrated robust schema.
func scratchInstanceDB(t *testing.T) *sql.DB {
	t.Helper()
	return dbtest.Open(t)
}

// Job 7001 moved from node-a to node-b and was then requeued on node-b; job
// 7002 now runs on node-a. The rows 7001 keeps of its replaced runs are
// closed, so a node's metrics go to whichever job is on it now.
func TestSlurmTasksMapNodesToTheLiveRowOnly(t *testing.T) {
	db := scratchInstanceDB(t)
	ctx := context.Background()
	for _, stmt := range []string{
		`INSERT INTO workload (uid, infra_type, name, root_uid) VALUES
		   ('w-7001', 'spur', 'moved', 'w-7001'), ('w-7002', 'spur', 'arrived', 'w-7002')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, parent_id, state, nodes, gpu_allocated) VALUES
		   ('7001:node-b', 'spur', 'moved:node-b', '7001', 'RUNNING', 'node-b', 8),
		   ('7001:node-a', 'spur', 'moved:node-a', '7001', 'SUPERSEDED', 'node-a', 8),
		   ('7001:node-b@1700000000', 'spur', 'moved:node-b', '7001', 'SUPERSEDED', 'node-b', 8),
		   ('7002:node-a', 'spur', 'arrived:node-a', '7002', 'RUNNING', 'node-a', 8)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		   ('spur', '7001:node-b', 'w-7001'), ('spur', '7001:node-a', 'w-7001'),
		   ('spur', '7001:node-b@1700000000', 'w-7001'), ('spur', '7002:node-a', 'w-7002')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	c := NewWorkloadCache(db, time.Minute)
	jobMap := map[string]*WorkloadInfo{}
	nodeMap := map[string][]*WorkloadInfo{}
	deviceMap := map[string]*WorkloadInfo{}
	if n, err := c.loadSlurmTasks(ctx, jobMap, nodeMap, deviceMap); err != nil || n != 2 {
		t.Fatalf("loaded %d tasks, %v; want 2", n, err)
	}

	uids := func(infos []*WorkloadInfo) []string {
		var out []string
		for _, info := range infos {
			out = append(out, info.WorkloadUID)
		}
		return out
	}
	if got := uids(nodeMap["node-a"]); len(got) != 1 || got[0] != "w-7002" {
		t.Errorf("node-a maps to %v, want only w-7002", got)
	}
	if got := uids(nodeMap["node-b"]); len(got) != 1 || got[0] != "w-7001" {
		t.Errorf("node-b maps to %v, want w-7001 once", got)
	}
	if info := deviceMap["node-a:0"]; info == nil || info.WorkloadUID != "w-7002" {
		t.Errorf("node-a:0 maps to %+v, want w-7002", info)
	}
	if info := jobMap["7001"]; info == nil || info.WorkloadUID != "w-7001" {
		t.Errorf("job 7001 maps to %+v, want w-7001", info)
	}
}

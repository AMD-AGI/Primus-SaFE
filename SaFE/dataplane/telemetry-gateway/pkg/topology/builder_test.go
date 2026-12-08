/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package topology

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/internal/dbtest"
)

func edges(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT from_uid || ' ' || relation_type || ' ' || to_uid FROM subject_relation`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func exec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func TestRebuildDerivesTheGraphAndPrunesWhatIsGone(t *testing.T) {
	db := dbtest.Open(t)
	exec(t, db,
		`INSERT INTO device (node_name, device_type, address, attributes) VALUES
		   ('node-a', 'gpu', 'gpu-0', '{"index":"0"}'),
		   ('node-a', 'gpu', 'gpu-x', '{}'),
		   ('node-a', 'rdma', 'nic-0', '{"ifname":"rdma0"}'),
		   ('node-a', 'nvme', 'disk-0', '{"index":"9"}')`,
		`INSERT INTO workload_instance_device (instance_id, container_id, node_name, device_id, address, start_at)
		   SELECT 'pod-1', 'c-1', 'node-a', id, address, NOW() FROM device WHERE address IN ('gpu-0', 'nic-0')`,
		`INSERT INTO workload (uid, infra_type, name, root_uid) VALUES ('w-1', 'kubernetes', 'train', 'w-1')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state) VALUES
		   ('pod-1', 'kubernetes', 'train-0', 'RUNNING'), ('pod-old', 'kubernetes', 'train-old', 'SUCCEEDED')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		   ('kubernetes', 'pod-1', 'w-1'), ('kubernetes', 'pod-old', 'w-1')`,
		`INSERT INTO subject_relation (from_uid, to_uid, relation_type, source, observed_at, updated_at)
		   VALUES ('pod:pod-1', 'node:node-b', 'llm_guess', 'llm', NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day')`,
	)
	b := NewBuilder(db, 0)
	if b.interval != 60*time.Second {
		t.Errorf("default interval = %s", b.interval)
	}
	if err := b.rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"gpu:node-a/0 on_node node:node-a",
		"pod:pod-1 llm_guess node:node-b",
		"pod:pod-1 on_node node:node-a",
		"pod:pod-1 uses gpu:node-a/0",
		"pod:pod-1 uses rdma:node-a/rdma0",
		"rdma:node-a/rdma0 on_node node:node-a",
		"workload:w-1 has_instance pod:pod-1",
	}
	if got := edges(t, db); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("edges:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// pod-1 finishes; its edges age out, the device edges and the llm edge stay.
	exec(t, db,
		`UPDATE workload_instance_device SET end_at = NOW()`,
		`UPDATE workload_instances SET state = 'SUCCEEDED' WHERE instance_id = 'pod-1'`,
	)
	if err := b.rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"gpu:node-a/0 on_node node:node-a",
		"pod:pod-1 llm_guess node:node-b",
		"rdma:node-a/rdma0 on_node node:node-a",
	}
	if got := edges(t, db); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("edges after pod-1 ended:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAFailedCollectorKeepsItsEdges(t *testing.T) {
	db := dbtest.Open(t)
	exec(t, db,
		`INSERT INTO device (node_name, device_type, address, attributes) VALUES ('node-a', 'gpu', 'gpu-0', '{"index":"0"}')`,
		`INSERT INTO workload_instance_device (instance_id, container_id, node_name, device_id, address, start_at)
		   SELECT 'pod-1', 'c-1', 'node-a', id, address, NOW() FROM device`,
	)
	b := NewBuilder(db, time.Minute)
	if err := b.rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The bindings query fails from now on; the device edge still refreshes.
	exec(t, db, `ALTER TABLE workload_instance_device RENAME TO workload_instance_device_away`)
	if err := b.rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"gpu:node-a/0 on_node node:node-a",
		"pod:pod-1 on_node node:node-a",
		"pod:pod-1 uses gpu:node-a/0",
	}
	if got := edges(t, db); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("edges after a failed collector:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRebuildOfAnEmptyInventoryKeepsTheGraph(t *testing.T) {
	db := dbtest.Open(t)
	exec(t, db, `INSERT INTO subject_relation (from_uid, to_uid, relation_type, source, observed_at, updated_at)
	  VALUES ('gpu:n/0', 'node:n', 'on_node', 'device', NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day')`)
	if err := NewBuilder(db, time.Minute).rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := edges(t, db); len(got) != 1 {
		t.Errorf("edges = %v; an empty cycle must not prune", got)
	}
}

func TestUpsertBatchesLargeEdgeSets(t *testing.T) {
	db := dbtest.Open(t)
	set := map[string]edge{}
	for i := 0; i < upsertBatchSize+7; i++ {
		e := edge{from: gpuUID("node-a", string(rune('a'+i%26))+strings.Repeat("x", i/26)), to: nodeUID("node-a"), rel: "on_node", source: "device"}
		set[e.from+"|"+e.to+"|"+e.rel] = e
	}
	n, err := NewBuilder(db, time.Minute).upsert(context.Background(), set)
	if err != nil || n != len(set) {
		t.Fatalf("upsert = %d, %v; want %d", n, err, len(set))
	}
}

func TestStartRebuildsUntilCancelled(t *testing.T) {
	db := dbtest.Open(t)
	exec(t, db, `INSERT INTO device (node_name, device_type, address, attributes) VALUES ('node-a', 'gpu', 'gpu-0', '{"index":"0"}')`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		NewBuilder(db, 10*time.Millisecond).Start(ctx)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(edges(t, db)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no edge built")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-done
}

func TestRebuildFailsWithoutADatabase(t *testing.T) {
	db, err := sql.Open("postgres", "host=127.0.0.1 port=1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	b := NewBuilder(db, time.Minute)
	if err := b.rebuild(context.Background()); err == nil {
		t.Error("rebuild succeeded without a database")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.Start(ctx)
	if _, err := b.upsert(context.Background(), map[string]edge{"x": {from: "a", to: "b", rel: "r", source: "device"}}); err == nil {
		t.Error("upsert succeeded without a database")
	}
	if _, err := b.prune(context.Background(), time.Now()); err == nil {
		t.Error("prune succeeded without a database")
	}
}

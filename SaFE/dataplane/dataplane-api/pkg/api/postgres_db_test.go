/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// testDSNVar names the Postgres the database-backed tests use, as in telemetry-gateway.
const testDSNVar = "DATAPLANE_TEST_DSN"

// gatewayMigrations are the migrations that build the robust schema dataplane-api reads, and
// migrationLockKey the advisory lock telemetry-gateway applies them under.
const (
	gatewayMigrations       = "../../../telemetry-gateway/pkg/migrations/sql"
	migrationLockKey  int64 = 0x5afeda7a0001
)

// containerEventDDL is container_event as container-event-exporter's EnsureSchema creates it.
const containerEventDDL = `
CREATE TABLE IF NOT EXISTS container_event (
    id              BIGSERIAL PRIMARY KEY,
    namespace       VARCHAR(256) NOT NULL,
    pod_name        VARCHAR(256) NOT NULL,
    pod_uid         VARCHAR(128),
    container_name  VARCHAR(256),
    event_type      VARCHAR(32) NOT NULL,
    reason          VARCHAR(128),
    message         TEXT,
    first_timestamp TIMESTAMPTZ NOT NULL,
    last_timestamp  TIMESTAMPTZ NOT NULL,
    count           INT DEFAULT 1,
    source_host     VARCHAR(256),
    source_component VARCHAR(128),
    involved_uid    VARCHAR(128),
    involved_kind   VARCHAR(64),
    involved_name   VARCHAR(256),
    created_at      TIMESTAMPTZ DEFAULT NOW()
);
ALTER TABLE container_event ADD COLUMN IF NOT EXISTS event_uid VARCHAR(128);
CREATE INDEX IF NOT EXISTS idx_container_event_ns ON container_event (namespace, last_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_container_event_pod_uid ON container_event (pod_uid, last_timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_container_event_reason ON container_event (reason, last_timestamp DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_container_event_event_uid ON container_event (event_uid);
CREATE INDEX IF NOT EXISTS idx_container_event_last_ts ON container_event (last_timestamp);
`

var schemaSeq atomic.Int64

// postgresDB is a database whose search path is a new schema holding the robust schema and
// container_event, dropped afterwards. It skips unless DATAPLANE_TEST_DSN names a Postgres.
func postgresDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv(testDSNVar)
	if dsn == "" {
		t.Skipf("%s not set; skipping database-backed test", testDSNVar)
	}
	schema := fmt.Sprintf("dataplane_api_%d_%d", time.Now().UnixNano(), schemaSeq.Add(1))
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
			t.Logf("drop schema %s: %v", schema, err)
		}
		admin.Close()
	})

	scoped := dsn + " search_path=" + schema
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		scoped = u.String()
	}
	db, err := sql.Open("postgres", scoped)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	files, err := filepath.Glob(filepath.Join(gatewayMigrations, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations in %s: %v", gatewayMigrations, err)
	}
	sort.Strings(files)
	// Schemas built at once in one database collide on the objects they share, so the build holds
	// telemetry-gateway's migration lock, as its own tests do.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrationLockKey); err != nil {
		t.Fatalf("take the migration lock: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrationLockKey) }()
	for _, f := range files {
		ddl, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(f), err)
		}
	}
	if _, err := conn.ExecContext(ctx, containerEventDDL); err != nil {
		t.Fatalf("container_event: %v", err)
	}
	return db
}

func seedDB(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func dbAPI(t *testing.T, db *sql.DB) *API {
	return newTestAPI(t, testConfig(), Stores{Postgres: store.NewPostgres(db, 10*time.Second)})
}

func eventUIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	out := []string{}
	for _, it := range body["items"].([]any) {
		out = append(out, it.(map[string]any)["event_uid"].(string))
	}
	return out
}

// A SaFE workload dispatched twice (k-0, then k-1 under the row SaFE pushed, with a ReplicaSet
// below it): any of its keys lists the events of all its objects and pods, newest first, and pages
// through them; another workload's in the same namespace are left out. The events query is
// answered from the pod_uid and namespace indexes.
func TestEventsOfAWorkloadOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid, labels, origin, created_at) VALUES
		  ('s-1', 'kubernetes', 'Workload', 'train-a', 'team-a', NULL, 's-1', NULL, 'primus-safe', NOW() - INTERVAL '2 hours'),
		  ('k-1', 'kubernetes', 'PyTorchJob', 'train-a', 'team-a', 's-1', 's-1', '{"primus-safe.workload.id":"train-a","primus-safe.workload.uid":"s-1"}', '', NOW() - INTERVAL '1 hour'),
		  ('k-0', 'kubernetes', 'PyTorchJob', 'train-a', 'team-a', NULL, 'k-0', '{"primus-safe.workload.id":"train-a"}', '', NOW() - INTERVAL '90 minutes'),
		  ('rs-1', 'kubernetes', 'ReplicaSet', 'train-a-x', 'team-a', 'k-1', 's-1', NULL, '', NOW()),
		  ('o-1', 'kubernetes', 'PyTorchJob', 'other', 'team-a', NULL, 'o-1', NULL, '', NOW())`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, created_at) VALUES
		  ('p-1', 'kubernetes', 'train-a-worker-0', 'team-a', 'RUNNING', NOW() - INTERVAL '50 minutes'),
		  ('p-0', 'kubernetes', 'train-a-worker-0', 'team-a', 'FAILED', NOW() - INTERVAL '80 minutes'),
		  ('p-9', 'kubernetes', 'other-0', 'team-a', 'RUNNING', NOW())`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'p-1', 'k-1'), ('kubernetes', 'p-1', 's-1'), ('kubernetes', 'p-0', 'k-0'), ('kubernetes', 'p-9', 'o-1')`,
		`INSERT INTO container_event (namespace, pod_name, pod_uid, involved_kind, involved_name, involved_uid, event_type, reason, message,
		   first_timestamp, last_timestamp, event_uid)
		 SELECT 'team-' || (g % 50), 'pod-' || g, 'uid-' || g, 'Pod', 'pod-' || g, 'uid-' || g, 'Normal', 'Pulled', 'x',
		   NOW() - g * INTERVAL '1 second', NOW() - g * INTERVAL '1 second', 'bulk-' || g
		 FROM generate_series(1, 20000) g`,
		`INSERT INTO container_event (namespace, pod_name, pod_uid, involved_kind, involved_name, involved_uid, event_type, reason, message,
		   first_timestamp, last_timestamp, event_uid) VALUES
		  ('team-a', 'train-a-worker-0', 'p-1', 'Pod', 'train-a-worker-0', 'p-1', 'Warning', 'BackOff', 'b', NOW() - INTERVAL '10 minutes', NOW() - INTERVAL '5 minutes', 'e-p1'),
		  ('team-a', 'train-a-worker-0', 'p-0', 'Pod', 'train-a-worker-0', 'p-0', 'Warning', 'Failed', 'f', NOW() - INTERVAL '70 minutes', NOW() - INTERVAL '70 minutes', 'e-p0'),
		  ('team-a', 'train-a-worker-0', '', 'PyTorchJob', 'train-a', 'k-1', 'Normal', 'SuccessfulCreatePod', 'c', NOW() - INTERVAL '55 minutes', NOW() - INTERVAL '55 minutes', 'e-k1'),
		  ('team-a', 'train-a-x-abc', '', 'ReplicaSet', 'train-a-x', 'rs-1', 'Normal', 'SuccessfulCreate', 'c', NOW() - INTERVAL '1 minute', NOW() - INTERVAL '1 minute', 'e-rs1'),
		  ('team-a', 'other-0', 'p-9', 'Pod', 'other-0', 'p-9', 'Normal', 'Started', 's', NOW(), NOW(), 'e-p9'),
		  ('team-a', 'other', '', 'PyTorchJob', 'other', 'o-1', 'Normal', 'Created', 'o', NOW(), NOW(), 'e-o1')`,
		`ANALYZE`,
	)
	a := dbAPI(t, db)
	want := []string{"e-rs1", "e-p1", "e-k1", "e-p0"}
	for _, key := range []string{"train-a", "s-1", "k-1", "k-0"} {
		rec := send(t, a, http.MethodGet, "/dataplane/v1/events?workload="+key, CallerDebugAgent, "")
		if got := eventUIDs(t, decode(t, rec)); rec.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %d %v, want %v", key, rec.Code, got, want)
		}
	}
	rec := send(t, a, http.MethodGet, "/dataplane/v1/events?workload=train-a&reason=Failed", CallerDebugAgent, "")
	if got := eventUIDs(t, decode(t, rec)); !reflect.DeepEqual(got, []string{"e-p0"}) {
		t.Errorf("with reason=Failed: %v", got)
	}

	var paged []string
	next := "/dataplane/v1/events?workload=train-a&limit=3"
	for i := 0; next != "" && i < 5; i++ {
		body := decode(t, send(t, a, http.MethodGet, next, CallerDebugAgent, ""))
		paged = append(paged, eventUIDs(t, body)...)
		next = ""
		if c, _ := body["continue"].(string); c != "" {
			next = "/dataplane/v1/events?workload=train-a&limit=3&continue=" + url.QueryEscape(c)
		}
	}
	if !reflect.DeepEqual(paged, want) {
		t.Errorf("paged = %v, want %v", paged, want)
	}

	scope := &workloadEventScope{pods: []string{"p-1", "p-0"}, objects: []eventObject{{"PyTorchJob", "train-a", "team-a"}, {"ReplicaSet", "train-a-x", "team-a"}}}
	var f where
	cond, args := scope.cond()
	f.add(cond, args...)
	rows, err := db.Query("EXPLAIN SELECT id FROM container_event"+f.sql()+" ORDER BY last_timestamp DESC, id DESC LIMIT 101", f.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	for _, index := range []string{"idx_container_event_pod_uid", "idx_container_event_ns"} {
		if !strings.Contains(plan.String(), index) {
			t.Errorf("the plan does not use %s:\n%s", index, plan.String())
		}
	}
	if strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("the plan scans container_event:\n%s", plan.String())
	}
}

// The instances of a workload, oldest first, read from a robust database without the containers
// column and then, once telemetry-gateway's migration 0002 has added it, with each pod's containers
// as the Pod informer writes them.
func TestInstanceContainersOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`ALTER TABLE workload_instances DROP COLUMN IF EXISTS containers`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid) VALUES ('k-1', 'kubernetes', 'PyTorchJob', 'train-a', 'ns', 'k-1')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, created_at) VALUES
		  ('p-2', 'kubernetes', 'train-a-worker-0', 'ns', 'RUNNING', '2026-12-09T06:00:05Z'),
		  ('p-1', 'kubernetes', 'train-a-master-0', 'ns', 'RUNNING', '2026-12-09T06:00:05Z'),
		  ('p-0', 'kubernetes', 'train-a-master-0', 'ns', 'FAILED', '2026-12-09T05:00:00Z')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'p-2', 'k-1'), ('kubernetes', 'p-1', 'k-1'), ('kubernetes', 'p-0', 'k-1')`,
	)
	a := dbAPI(t, db)
	get := func() []any {
		t.Helper()
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/k-1/instances", CallerDebugAgent, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		items := decode(t, rec)["items"].([]any)
		var order []string
		for _, it := range items {
			order = append(order, it.(map[string]any)["pod_uid"].(string))
		}
		if !reflect.DeepEqual(order, []string{"p-0", "p-1", "p-2"}) {
			t.Errorf("order = %v, want oldest first, then by pod uid", order)
		}
		return items
	}
	for _, it := range get() {
		if c, ok := it.(map[string]any)["containers"]; ok {
			t.Errorf("containers %v without the column", c)
		}
	}

	seedDB(t, db,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB`,
		`UPDATE workload_instances SET containers = '[{"name":"pytorch","image":"train:1","restart_count":1,
		   "current":{"state":"running","started_at":"2026-12-09T06:41:05Z"},
		   "last_termination":{"exit_code":137,"signal":9,"reason":"OOMKilled","started_at":"2026-12-09T06:00:42Z","finished_at":"2026-12-09T06:40:58Z"}}]'
		 WHERE instance_id = 'p-1'`,
	)
	items := get()
	jsonEqual(t, mustJSON(items[1].(map[string]any)["containers"]), []any{map[string]any{
		"name": "pytorch", "image": "train:1", "state": "running", "restart_count": 1, "started_at": "2026-12-09T06:41:05.000Z",
		"last_termination": map[string]any{"exit_code": 137, "signal": 9, "reason": "OOMKilled",
			"started_at": "2026-12-09T06:00:42.000Z", "finished_at": "2026-12-09T06:40:58.000Z"},
	}})
	if c, ok := items[0].(map[string]any)["containers"]; ok {
		t.Errorf("containers %v of a pod without a record", c)
	}
}

// The stops of a workload's instances and of the workload, read from container_event, pod_status
// and Robust's fail_reason and fail_detail:
//
//   - p-twice was stopped twice: the newest stop event is its stop, a stop reason's event that is not
//     job-manager's and another pod's event are passed over;
//   - p-both has a stop event and a DisruptionTarget condition: the event wins;
//   - p-evicted has only the condition, p-deleted only a deletion while running, p-robust Robust's
//     Deleted, p-done a deletion after it succeeded (null) and p-ended the clean-up after the end;
//
// the workload's stop is the earliest stop event but the clean-up's, and another workload whose pods
// were not stopped has a null stop.
func TestStopsOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB`,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS pod_status JSONB`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, labels, created_at) VALUES
		  ('k-1', 'kubernetes', 'PyTorchJob', 'train-a', 'ns', 'k-1', '{"primus-safe.workload.id":"train-a"}', '2026-12-09T05:00:00Z'),
		  ('k-2', 'kubernetes', 'PyTorchJob', 'train-b', 'ns', 'k-2', '{"primus-safe.workload.id":"train-b"}', '2026-12-09T04:00:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, created_at, end_time, pod_status, fail_reason, fail_detail) VALUES
		  ('p-twice', 'kubernetes', 'a-0', 'ns', 'COMPLETED', '2026-12-09T06:00:00Z', '2026-12-09T07:00:00Z', NULL, NULL, NULL),
		  ('p-both', 'kubernetes', 'a-1', 'ns', 'FAILED', '2026-12-09T06:00:01Z', '2026-12-09T07:00:00Z',
		   '{"disruption_target":{"type":"DisruptionTarget","status":"True","reason":"DeletionByTaintManager","message":"taint","last_transition_time":"2026-12-09T06:10:00Z"}}', NULL, NULL),
		  ('p-evicted', 'kubernetes', 'a-2', 'ns', 'FAILED', '2026-12-09T06:00:02Z', '2026-12-09T07:00:00Z',
		   '{"reason":"Evicted","disruption_target":{"type":"DisruptionTarget","status":"True","reason":"EvictionByEvictionAPI","message":"Eviction API: evicting","last_transition_time":"2026-12-09T06:20:00Z"}}', NULL, NULL),
		  ('p-deleted', 'kubernetes', 'a-3', 'ns', 'COMPLETED', '2026-12-09T06:00:03Z', '2026-12-09T07:00:00Z',
		   '{"deletion":{"requested_at":"2026-12-09T06:50:00Z","phase":"Running"}}', NULL, NULL),
		  ('p-robust', 'kubernetes', 'a-4', 'ns', 'CANCELLED', '2026-12-09T06:00:04Z', '2026-12-09T07:00:00Z', NULL, 'Deleted', '{"deleted_at":"2026-12-09T06:55:00Z"}'),
		  ('p-done', 'kubernetes', 'a-5', 'ns', 'COMPLETED', '2026-12-09T06:00:05Z', '2026-12-09T06:30:00Z',
		   '{"deletion":{"requested_at":"2026-12-09T06:40:00Z","phase":"Succeeded"}}', NULL, NULL),
		  ('p-ended', 'kubernetes', 'a-6', 'ns', 'COMPLETED', '2026-12-09T06:00:06Z', '2026-12-09T07:00:00Z', NULL, NULL, NULL),
		  ('p-b', 'kubernetes', 'b-0', 'ns', 'COMPLETED', '2026-12-09T04:00:00Z', '2026-12-09T05:00:00Z', NULL, NULL, NULL)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'p-twice', 'k-1'), ('kubernetes', 'p-both', 'k-1'), ('kubernetes', 'p-evicted', 'k-1'),
		  ('kubernetes', 'p-deleted', 'k-1'), ('kubernetes', 'p-robust', 'k-1'), ('kubernetes', 'p-done', 'k-1'),
		  ('kubernetes', 'p-ended', 'k-1'), ('kubernetes', 'p-b', 'k-2')`,
		`INSERT INTO container_event (namespace, pod_name, pod_uid, involved_kind, involved_name, involved_uid, event_type, reason, message,
		   first_timestamp, last_timestamp, source_component, event_uid) VALUES
		  ('ns', 'a-0', 'p-twice', 'Pod', 'a-0', 'p-twice', 'Normal', 'LowUtilizationReclaimed',
		   'workload=train-a stopReason=low_utilization actor=platform: idle', '2026-12-09T06:05:00Z', '2026-12-09T06:05:00Z', 'primus-safe-job-manager', 'e-1'),
		  ('ns', 'a-0', 'p-twice', 'Pod', 'a-0', 'p-twice', 'Normal', 'StoppedByUser',
		   'workload=train-a stopReason=manual actor="user:Doe, Jane": the workload is stopped by Doe, Jane', '2026-12-09T06:45:00Z', '2026-12-09T06:45:00Z', 'primus-safe-job-manager', 'e-2'),
		  ('ns', 'a-0', 'p-twice', 'Pod', 'a-0', 'p-twice', 'Warning', 'TimedOut', 'probe timed out', '2026-12-09T06:58:00Z', '2026-12-09T06:58:00Z', 'kubelet', 'e-3'),
		  ('ns', 'a-0', 'p-twice', 'Pod', 'a-0', 'p-twice', 'Warning', 'BackOff', 'workload=x stopReason=y', '2026-12-09T06:59:00Z', '2026-12-09T06:59:00Z', 'kubelet', 'e-4'),
		  ('ns', 'a-1', 'p-both', 'Pod', 'a-1', 'p-both', 'Normal', 'OwnerEnded',
		   'workload=train-a stopReason=owner_cascade', '2026-12-09T06:15:00Z', '2026-12-09T06:15:00Z', 'primus-safe-job-manager', 'e-5'),
		  ('ns', 'a-6', 'p-ended', 'Pod', 'a-6', 'p-ended', 'Normal', 'WorkloadEnded',
		   'workload=train-a stopReason=ended actor=platform', '2026-12-09T06:01:00Z', '2026-12-09T06:01:00Z', 'primus-safe-job-manager', 'e-6'),
		  ('ns', 'b-0', 'p-b', 'Pod', 'b-0', 'p-b', 'Normal', 'Pulled', 'pulled', '2026-12-09T04:01:00Z', '2026-12-09T04:01:00Z', 'kubelet', 'e-7')`,
	)
	a := dbAPI(t, db)
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a/instances", CallerDebugAgent, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	stops := map[string]any{}
	for _, it := range decode(t, rec)["items"].([]any) {
		item := it.(map[string]any)
		stops[item["pod_uid"].(string)] = item["stop"]
	}
	jsonEqual(t, mustJSON(stops), map[string]any{
		"p-twice":   map[string]any{"kind": "manual", "actor": "user:Doe, Jane", "time": "2026-12-09T06:45:00.000Z", "message": "the workload is stopped by Doe, Jane"},
		"p-both":    map[string]any{"kind": "owner_ended", "actor": "platform", "time": "2026-12-09T06:15:00.000Z", "message": ""},
		"p-evicted": map[string]any{"kind": "evicted", "actor": "eviction-api", "time": "2026-12-09T06:20:00.000Z", "message": "Eviction API: evicting"},
		"p-deleted": map[string]any{"kind": "deleted", "actor": "", "time": "2026-12-09T06:50:00.000Z", "message": ""},
		"p-robust":  map[string]any{"kind": "deleted", "actor": "", "time": "2026-12-09T06:55:00.000Z", "message": ""},
		"p-done":    nil,
		"p-ended":   map[string]any{"kind": "ended", "actor": "platform", "time": "2026-12-09T06:01:00.000Z", "message": ""},
	})

	wantStop := map[string]any{"kind": "low_utilization", "actor": "platform", "time": "2026-12-09T06:05:00.000Z", "message": "idle"}
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-a", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), wantStop)
	list := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads?namespace=ns", CallerDebugAgent, ""))["items"].([]any)
	if len(list) != 2 {
		t.Fatalf("listed %d workloads", len(list))
	}
	jsonEqual(t, mustJSON(list[0].(map[string]any)["stop"]), wantStop)
	if stop, ok := list[1].(map[string]any)["stop"]; !ok || stop != nil {
		t.Errorf("train-b stop = %v (present %v), want null", stop, ok)
	}
}

// Pods the kubelet ended at their own activeDeadlineSeconds, read as a timeout by the kubelet, on
// each instance and on the workload at the first such pod's end, from pod_status or, before the
// cutover, from Robust's fail_detail (train-e); job-manager's own timeout event wins for its workload.
func TestDeadlineExceededStopsOnPostgres(t *testing.T) {
	db := postgresDB(t)
	deadline := `'{"reason":"DeadlineExceeded","message":"Pod was active on the node longer than the specified deadline"}'`
	seedDB(t, db,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB`,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS pod_status JSONB`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, labels, created_at) VALUES
		  ('k-c', 'kubernetes', 'PyTorchJob', 'train-c', 'ns', 'k-c', '{"primus-safe.workload.id":"train-c"}', '2026-12-12T03:09:00Z'),
		  ('k-d', 'kubernetes', 'PyTorchJob', 'train-d', 'ns', 'k-d', '{"primus-safe.workload.id":"train-d"}', '2026-12-12T03:00:00Z'),
		  ('k-e', 'kubernetes', 'PyTorchJob', 'train-e', 'ns', 'k-e', '{"primus-safe.workload.id":"train-e"}', '2026-12-11T03:00:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, created_at, end_time, pod_status, fail_reason, fail_detail) VALUES
		  ('c-0', 'kubernetes', 'c-master-0', 'ns', 'FAILED', '2026-12-12T03:09:51Z', '2026-12-12T03:19:57Z', `+deadline+`, NULL, NULL),
		  ('c-1', 'kubernetes', 'c-worker-0', 'ns', 'FAILED', '2026-12-12T03:09:52Z', '2026-12-12T03:19:56Z', `+deadline+`, NULL, NULL),
		  ('d-0', 'kubernetes', 'd-master-0', 'ns', 'FAILED', '2026-12-12T03:00:00Z', '2026-12-12T03:12:00Z', `+deadline+`, NULL, NULL),
		  ('e-0', 'kubernetes', 'e-master-0', 'ns', 'FAILED', '2026-12-11T03:00:00Z', '2026-12-11T04:00:00Z', NULL, 'Failed', '{"pod_reason":"DeadlineExceeded"}'),
		  ('e-1', 'kubernetes', 'e-worker-0', 'ns', 'FAILED', '2026-12-11T03:00:01Z', '2026-12-11T04:00:01Z', NULL, 'Failed', 'not json, DeadlineExceeded')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'c-0', 'k-c'), ('kubernetes', 'c-1', 'k-c'), ('kubernetes', 'd-0', 'k-d'),
		  ('kubernetes', 'e-0', 'k-e'), ('kubernetes', 'e-1', 'k-e')`,
		`INSERT INTO container_event (namespace, pod_name, pod_uid, involved_kind, involved_name, involved_uid, event_type, reason, message,
		   first_timestamp, last_timestamp, source_component, event_uid) VALUES
		  ('ns', 'd-master-0', 'd-0', 'Pod', 'd-master-0', 'd-0', 'Normal', 'TimedOut',
		   'workload=train-d stopReason=timeout actor=platform', '2026-12-12T03:10:00Z', '2026-12-12T03:10:00Z', 'primus-safe-job-manager', 'e-d')`,
	)
	a := dbAPI(t, db)
	message := "Pod was active on the node longer than the specified deadline"
	rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-c/instances", CallerDebugAgent, "")
	stops := map[string]any{}
	for _, it := range decode(t, rec)["items"].([]any) {
		item := it.(map[string]any)
		stops[item["pod_uid"].(string)] = item["stop"]
	}
	jsonEqual(t, mustJSON(stops), map[string]any{
		"c-0": map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-12T03:19:57.000Z", "message": message},
		"c-1": map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-12T03:19:56.000Z", "message": message},
	})
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-c", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-12T03:19:56.000Z", "message": message})

	body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-d", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "platform", "time": "2026-12-12T03:10:00.000Z", "message": ""})

	rec = send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-e/instances", CallerDebugAgent, "")
	stops = map[string]any{}
	for _, it := range decode(t, rec)["items"].([]any) {
		item := it.(map[string]any)
		stops[item["pod_uid"].(string)] = item["stop"]
	}
	jsonEqual(t, mustJSON(stops), map[string]any{
		"e-0": map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-11T04:00:00.000Z", "message": ""},
		"e-1": nil,
	})
	body = decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/train-e", CallerDebugAgent, ""))
	jsonEqual(t, mustJSON(body["stop"]), map[string]any{"kind": "timeout", "actor": "kubelet", "time": "2026-12-11T04:00:00.000Z", "message": ""})
}

// The fields an instance reads from pod_status, its containers and its image pull events, and the
// reason of a row Robust's workload-manager wrote.
func TestInstanceStatusFieldsOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB`,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS pod_status JSONB`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, labels, created_at) VALUES
		  ('k-f', 'kubernetes', 'PyTorchJob', 'train-f', 'ns', 'k-f', '{"primus-safe.workload.id":"train-f"}', '2026-12-12T03:00:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, created_at, start_time, containers, pod_status, fail_reason, fail_detail) VALUES
		  ('f-0', 'kubernetes', 'f-master-0', 'ns', 'RUNNING', '2026-12-12T03:00:00Z', '2026-12-12T03:00:02Z', NULL,
		   '{"reason":"","scheduled":{"reason":"Scheduled","time":"2026-12-12T03:00:01Z"},"role":"master","replica_index":0,"first_running_at":"2026-12-12T03:04:39.5Z","waiting":[{"reason":"Init:ImagePullBackOff","message":"back-off","since":"2026-12-12T03:00:10Z"}],"deletion":{"requested_at":"2026-12-12T03:20:00Z","phase":"Running"}}',
		   NULL, NULL),
		  ('f-1', 'kubernetes', 'f-worker-0', 'ns', 'FAILED', '2026-12-12T03:00:00Z', NULL,
		   '[{"name":"main","current":{"state":"terminated","started_at":"2026-12-12T03:01:00Z"}}]', NULL,
		   'Error', '{"pod_reason":"DeadlineExceeded"}'),
		  ('f-2', 'kubernetes', 'f-worker-1', 'ns', 'RUNNING', '2026-12-12T03:00:00Z', NULL, NULL, '{"first_running_at":"2026-12-12T03:01:00Z"}', NULL, NULL),
		  ('f-3', 'kubernetes', 'f-worker-2', 'ns', 'RUNNING', '2026-12-12T03:00:00Z', NULL, NULL, '{"first_running_at":"2026-12-12T03:01:00Z"}', NULL, NULL),
		  ('f-4', 'kubernetes', 'f-worker-3', 'ns', 'PENDING', '2026-12-12T03:00:00Z', NULL, NULL, '{}', NULL, NULL),
		  ('f-5', 'kubernetes', 'f-worker-4', 'ns', 'RUNNING', '2026-12-12T03:00:00Z', NULL,
		   '[{"name":"sidecar","restart_count":0,"current":{"state":"running","started_at":"2026-12-12T03:00:10Z"}},{"name":"main","restart_count":0,"current":{"state":"running","started_at":"2026-12-12T03:25:05Z"}}]',
		   '{"first_running_at":"2026-12-12T03:00:10Z"}', NULL, NULL),
		  ('f-6', 'kubernetes', 'f-worker-5', 'ns', 'PENDING', '2026-12-12T03:00:00Z', NULL,
		   '[{"name":"sidecar","restart_count":0,"current":{"state":"running","started_at":"2026-12-12T03:00:10Z"}},{"name":"main","restart_count":0,"current":{"state":"waiting"}}]',
		   '{"first_running_at":"2026-12-12T03:00:10Z"}', NULL, NULL),
		  ('f-7', 'kubernetes', 'f-worker-6', 'ns', 'RUNNING', '2026-12-12T03:00:00Z', NULL,
		   '[{"name":"main","restart_count":1,"current":{"state":"waiting"},"last_termination":{"started_at":"2026-12-12T03:05:00Z"}}]',
		   '{"first_running_at":"2026-12-12T03:01:00Z"}', NULL, NULL),
		  ('f-8', 'kubernetes', 'f-worker-7', 'ns', 'PENDING', '2026-12-12T03:00:00Z', NULL,
		   '[{"name":"sidecar","restart_count":0,"current":{"state":"running","started_at":"2026-12-12T03:00:10Z"}},{"name":"main","restart_count":0,"current":{"state":"waiting"}}]',
		   '{"first_running_at":"2026-12-12T03:00:10Z"}', NULL, NULL)`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'f-0', 'k-f'), ('kubernetes', 'f-1', 'k-f'),
		  ('kubernetes', 'f-2', 'k-f'), ('kubernetes', 'f-3', 'k-f'), ('kubernetes', 'f-4', 'k-f'), ('kubernetes', 'f-5', 'k-f'), ('kubernetes', 'f-6', 'k-f'),
		  ('kubernetes', 'f-7', 'k-f'), ('kubernetes', 'f-8', 'k-f')`,
		`INSERT INTO container_event (namespace, pod_name, pod_uid, involved_kind, involved_name, involved_uid, event_type, reason, message,
		   first_timestamp, last_timestamp, source_component, event_uid) VALUES
		  ('ns', 'f-master-0', 'f-0', 'Pod', 'f-master-0', 'f-0', 'Normal', 'Pulling', 'Pulling image "init:1"', '2026-12-12T03:00:05Z', '2026-12-12T03:00:05Z', 'kubelet', 'p-1'),
		  ('ns', 'f-master-0', 'f-0', 'Pod', 'f-master-0', 'f-0', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:02:00Z', '2026-12-12T03:03:00Z', 'kubelet', 'p-2'),
		  ('ns', 'f-master-0', 'f-0', 'Pod', 'f-master-0', 'f-0', 'Normal', 'Pulled', 'Successfully pulled image "train:1"', '2026-12-12T03:04:30Z', '2026-12-12T03:04:30Z', 'kubelet', 'p-3'),
		  ('ns', 'f-worker-0', 'f-1', 'Pod', 'f-worker-0', 'f-1', 'Normal', 'Pulled', 'Container image "train:1" already present on machine', '2026-12-12T03:00:50Z', '2026-12-12T03:00:50Z', 'kubelet', 'p-4'),
		  -- f-2 crash-loops after its first start at 03:01:00: the kubelet pulls and reports Pulled on
		  -- every restart, in the same Event objects and in later ones.
		  ('ns', 'f-worker-1', 'f-2', 'Pod', 'f-worker-1', 'f-2', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:00:05Z', '2026-12-12T08:59:58Z', 'kubelet', 'p-5'),
		  ('ns', 'f-worker-1', 'f-2', 'Pod', 'f-worker-1', 'f-2', 'Normal', 'Pulled', 'Successfully pulled image "train:1"', '2026-12-12T03:00:55Z', '2026-12-12T09:00:00Z', 'kubelet', 'p-6'),
		  ('ns', 'f-worker-1', 'f-2', 'Pod', 'f-worker-1', 'f-2', 'Normal', 'Pulled', 'Successfully pulled image "train:1"', '2026-12-12T05:00:00Z', '2026-12-12T09:00:00Z', 'kubelet', 'p-7'),
		  -- f-3 restarts with its image on the node: only "already present", until 09:00.
		  ('ns', 'f-worker-2', 'f-3', 'Pod', 'f-worker-2', 'f-3', 'Normal', 'Pulled', 'Container image "train:1" already present on machine', '2026-12-12T03:00:50Z', '2026-12-12T09:00:00Z', 'kubelet', 'p-8'),
		  ('ns', 'f-worker-2', 'f-3', 'Pod', 'f-worker-2', 'f-3', 'Normal', 'Pulled', 'Container image "train:1" already present on machine', '2026-12-12T06:00:00Z', '2026-12-12T09:00:00Z', 'kubelet', 'p-9'),
		  -- f-4 has not started: it is still pulling, after a pull that failed.
		  ('ns', 'f-worker-3', 'f-4', 'Pod', 'f-worker-3', 'f-4', 'Normal', 'Pulling', 'Pulling image "big:1"', '2026-12-12T03:00:05Z', '2026-12-12T03:30:00Z', 'kubelet', 'p-10'),
		  ('ns', 'f-worker-3', 'f-4', 'Pod', 'f-worker-3', 'f-4', 'Normal', 'Pulled', 'Successfully pulled image "init:1"', '2026-12-12T03:00:20Z', '2026-12-12T03:00:30Z', 'kubelet', 'p-11'),
		  -- f-5 starts its sidecar, whose image is on the node, then pulls the main container's image
		  -- for 25 minutes; f-6 is still pulling it.
		  ('ns', 'f-worker-4', 'f-5', 'Pod', 'f-worker-4', 'f-5', 'Normal', 'Pulled', 'Container image "side:1" already present on machine', '2026-12-12T03:00:09Z', '2026-12-12T03:00:09Z', 'kubelet', 'p-12'),
		  ('ns', 'f-worker-4', 'f-5', 'Pod', 'f-worker-4', 'f-5', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:00:11Z', '2026-12-12T03:00:11Z', 'kubelet', 'p-13'),
		  ('ns', 'f-worker-4', 'f-5', 'Pod', 'f-worker-4', 'f-5', 'Normal', 'Pulled', 'Successfully pulled image "train:1"', '2026-12-12T03:25:00Z', '2026-12-12T03:25:00Z', 'kubelet', 'p-14'),
		  ('ns', 'f-worker-5', 'f-6', 'Pod', 'f-worker-5', 'f-6', 'Normal', 'Pulled', 'Container image "side:1" already present on machine', '2026-12-12T03:00:09Z', '2026-12-12T03:00:09Z', 'kubelet', 'p-15'),
		  ('ns', 'f-worker-5', 'f-6', 'Pod', 'f-worker-5', 'f-6', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:00:11Z', '2026-12-12T03:00:11Z', 'kubelet', 'p-16'),
		  -- f-7 waits in its back-off after one restart, whose already-present Pulled is at 03:04:59.
		  ('ns', 'f-worker-6', 'f-7', 'Pod', 'f-worker-6', 'f-7', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:00:05Z', '2026-12-12T03:00:05Z', 'kubelet', 'p-17'),
		  ('ns', 'f-worker-6', 'f-7', 'Pod', 'f-worker-6', 'f-7', 'Normal', 'Pulled', 'Successfully pulled image "train:1"', '2026-12-12T03:00:50Z', '2026-12-12T03:00:50Z', 'kubelet', 'p-18'),
		  ('ns', 'f-worker-6', 'f-7', 'Pod', 'f-worker-6', 'f-7', 'Normal', 'Pulled', 'Container image "train:1" already present on machine', '2026-12-12T03:04:59Z', '2026-12-12T03:04:59Z', 'kubelet', 'p-19'),
		  -- f-8 is f-6 with the main container's Pulling in the second of the sidecar's Pulled.
		  ('ns', 'f-worker-7', 'f-8', 'Pod', 'f-worker-7', 'f-8', 'Normal', 'Pulled', 'Container image "side:1" already present on machine', '2026-12-12T03:00:09Z', '2026-12-12T03:00:09Z', 'kubelet', 'p-20'),
		  ('ns', 'f-worker-7', 'f-8', 'Pod', 'f-worker-7', 'f-8', 'Normal', 'Pulling', 'Pulling image "train:1"', '2026-12-12T03:00:09Z', '2026-12-12T03:00:09Z', 'kubelet', 'p-21')`,
	)
	rec := send(t, dbAPI(t, db), http.MethodGet, "/dataplane/v1/workloads/train-f/instances", CallerDebugAgent, "")
	items := decode(t, rec)["items"].([]any)
	if len(items) != 9 {
		t.Fatalf("%d instances: %s", len(items), rec.Body.String())
	}
	pick := func(item any, keys ...string) map[string]any {
		out := map[string]any{}
		for _, k := range keys {
			if v, ok := item.(map[string]any)[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	keys := []string{"reason", "role", "replica_index", "scheduled", "image_pull", "pending_seconds", "deleted_at", "waiting"}
	jsonEqual(t, mustJSON(pick(items[0], keys...)), map[string]any{
		"role": "master", "replica_index": 0,
		"scheduled":       map[string]any{"reason": "Scheduled", "time": "2026-12-12T03:00:01.000Z"},
		"image_pull":      map[string]any{"started_at": "2026-12-12T03:00:05.000Z", "finished_at": "2026-12-12T03:04:30.000Z"},
		"pending_seconds": 279.5,
		"deleted_at":      "2026-12-12T03:20:00.000Z",
		"waiting":         []any{map[string]any{"reason": "Init:ImagePullBackOff", "message": "back-off", "since": "2026-12-12T03:00:10.000Z"}},
	})
	jsonEqual(t, mustJSON(pick(items[1], keys...)), map[string]any{
		"reason":          "DeadlineExceeded",
		"image_pull":      map[string]any{"finished_at": "2026-12-12T03:00:50.000Z"},
		"pending_seconds": 60,
	})
	// Restarts after the first start do not move the pull; a pod not started has every event so far,
	// and no end while a pull runs after the last one done.
	jsonEqual(t, mustJSON(items[2].(map[string]any)["image_pull"]), map[string]any{"started_at": "2026-12-12T03:00:05.000Z", "finished_at": "2026-12-12T03:00:55.000Z"})
	jsonEqual(t, mustJSON(items[3].(map[string]any)["image_pull"]), map[string]any{"finished_at": "2026-12-12T03:00:50.000Z"})
	jsonEqual(t, mustJSON(items[4].(map[string]any)["image_pull"]), map[string]any{"started_at": "2026-12-12T03:00:05.000Z"})
	// The main container's pull after the sidecar started counts, done or still running; the wait
	// still ends at the first start.
	jsonEqual(t, mustJSON(pick(items[5], "image_pull", "pending_seconds")), map[string]any{
		"image_pull": map[string]any{"started_at": "2026-12-12T03:00:11.000Z", "finished_at": "2026-12-12T03:25:00.000Z"}, "pending_seconds": 10})
	jsonEqual(t, mustJSON(items[6].(map[string]any)["image_pull"]), map[string]any{"started_at": "2026-12-12T03:00:11.000Z"})
	// The back-off after a restart does not move the end; a Pulling in the second of the Pulled before
	// it is a pull still running.
	jsonEqual(t, mustJSON(items[7].(map[string]any)["image_pull"]), map[string]any{"started_at": "2026-12-12T03:00:05.000Z", "finished_at": "2026-12-12T03:00:50.000Z"})
	jsonEqual(t, mustJSON(items[8].(map[string]any)["image_pull"]), map[string]any{"started_at": "2026-12-12T03:00:09.000Z"})
}

// A row that stores no phase or end has them derived from its instances; a stored one is never
// replaced, and no end is derived while the stored phase is one of a running workload. The phase
// filter and the start of the range read the derived ones.
func TestDerivedPhaseAndEndOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, user_name, phase, end_at, created_at) VALUES
		  ('w-run', 'kubernetes', 'Job', 'run', 'ns', 'w-run', 'alice', '', NULL, '2026-12-01T00:00:00Z'),
		  ('w-fail', 'kubernetes', 'Job', 'fail', 'ns', 'w-fail', NULL, '', NULL, '2026-12-01T00:01:00Z'),
		  ('w-ok', 'kubernetes', 'Job', 'ok', 'ns', 'w-ok', 'bob', '', NULL, '2026-12-01T00:02:00Z'),
		  ('w-pend', 'kubernetes', 'Job', 'pend', 'ns', 'w-pend', NULL, '', NULL, '2026-12-01T00:03:00Z'),
		  ('w-none', 'kubernetes', 'Job', 'none', 'ns', 'w-none', NULL, '', NULL, '2026-12-01T00:04:00Z'),
		  ('w-stored', 'kubernetes', 'Workload', 'stored', 'ns', 'w-stored', NULL, 'Running', NULL, '2026-12-01T00:05:00Z'),
		  ('w-ended', 'kubernetes', 'Job', 'ended', 'ns', 'w-ended', NULL, '', '2026-12-01T09:00:00Z', '2026-12-01T00:06:00Z'),
		  ('w-stopped', 'kubernetes', 'Workload', 'stopped', 'ns', 'w-stopped', NULL, 'Stopped', NULL, '2026-12-01T00:07:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, end_time) VALUES
		  ('p1', 'kubernetes', 'p1', 'RUNNING', NULL), ('p2', 'kubernetes', 'p2', 'COMPLETED', '2026-12-01T01:00:00Z'),
		  ('p3', 'kubernetes', 'p3', 'FAILED', '2026-12-01T02:00:00Z'), ('p4', 'kubernetes', 'p4', 'COMPLETED', '2026-12-01T03:00:00Z'),
		  ('p5', 'kubernetes', 'p5', 'COMPLETED', '2026-12-01T04:00:00Z'), ('p6', 'kubernetes', 'p6', 'COMPLETED', NULL),
		  ('p7', 'kubernetes', 'p7', 'PENDING', NULL),
		  ('p8', 'kubernetes', 'p8', 'COMPLETED', '2026-12-01T05:00:00Z'),
		  ('p9', 'kubernetes', 'p9', 'RUNNING', NULL),
		  ('p10', 'kubernetes', 'p10', 'FAILED', '2026-12-01T06:00:00Z')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'p1', 'w-run'), ('kubernetes', 'p2', 'w-run'),
		  ('kubernetes', 'p3', 'w-fail'), ('kubernetes', 'p4', 'w-fail'),
		  ('kubernetes', 'p5', 'w-ok'), ('kubernetes', 'p6', 'w-ok'),
		  ('kubernetes', 'p7', 'w-pend'),
		  ('kubernetes', 'p8', 'w-stored'),
		  ('kubernetes', 'p9', 'w-ended'),
		  ('kubernetes', 'p10', 'w-stopped')`,
	)
	a := dbAPI(t, db)
	for uid, want := range map[string][3]string{
		"w-run":     {"Running", "", "alice"},
		"w-fail":    {"Failed", "2026-12-01T03:00:00.000Z", ""},
		"w-ok":      {"Succeeded", "2026-12-01T04:00:00.000Z", "bob"},
		"w-pend":    {"Pending", "", ""},
		"w-none":    {"", "", ""},
		"w-stored":  {"Running", "", ""},
		"w-ended":   {"Running", "2026-12-01T09:00:00.000Z", ""},
		"w-stopped": {"Stopped", "2026-12-01T06:00:00.000Z", ""},
	} {
		body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/"+uid, CallerDebugAgent, ""))
		finished, _ := body["finished_at"].(string)
		if body["phase"] != want[0] || finished != want[1] || body["user"] != want[2] {
			t.Errorf("%s: phase %v finished_at %q user %v, want %v", uid, body["phase"], finished, body["user"], want)
		}
	}

	list := func(query string) []string {
		t.Helper()
		body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads?"+query, CallerDebugAgent, ""))
		var uids []string
		for _, it := range body["items"].([]any) {
			uids = append(uids, it.(map[string]any)["uid"].(string))
		}
		if int(body["total"].(float64)) != len(uids) {
			t.Errorf("%s: total %v for %d items", query, body["total"], len(uids))
		}
		return uids
	}
	if got := list("phase=Running"); !reflect.DeepEqual(got, []string{"w-ended", "w-stored", "w-run"}) {
		t.Errorf("phase=Running = %v", got)
	}
	if got := list("phase=Failed"); !reflect.DeepEqual(got, []string{"w-fail"}) {
		t.Errorf("phase=Failed = %v", got)
	}
	// Finished before 05:30: w-fail (03:00) and w-ok (04:00) are out; w-stopped ended at 06:00.
	if got := list("start=2026-12-01T05:30:00Z"); !reflect.DeepEqual(got, []string{"w-stopped", "w-ended", "w-stored", "w-none", "w-pend", "w-run"}) {
		t.Errorf("start = %v", got)
	}
}

// A row that stores no GPU request has the most GPUs its instances asked for at one time: pods side
// by side add up, one that replaced another does not, nor does an earlier run of a Slurm or Spur
// job, and a stored request is never replaced.
func TestDerivedGPURequestOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, gpu_request, created_at) VALUES
		  ('g-parallel', 'kubernetes', 'PyTorchJob', 'parallel', 'ns', 'g-parallel', 0, '2026-12-01T00:00:00Z'),
		  ('g-restart', 'kubernetes', 'PyTorchJob', 'restart', 'ns', 'g-restart', 0, '2026-12-01T00:01:00Z'),
		  ('g-adjacent', 'kubernetes', 'PyTorchJob', 'adjacent', 'ns', 'g-adjacent', 0, '2026-12-01T00:02:00Z'),
		  ('g-backwards', 'kubernetes', 'Sandbox', 'backwards', 'ns', 'g-backwards', 0, '2026-12-01T00:03:00Z'),
		  ('g-pending', 'kubernetes', 'PyTorchJob', 'pending', 'ns', 'g-pending', 0, '2026-12-01T00:04:00Z'),
		  ('g-stored', 'kubernetes', 'Workload', 'stored', 'ns', 'g-stored', 32, '2026-12-01T00:05:00Z'),
		  ('g-cpu', 'kubernetes', 'Job', 'cpu', 'ns', 'g-cpu', 0, '2026-12-01T00:06:00Z'),
		  ('g-none', 'kubernetes', 'Job', 'none', 'ns', 'g-none', 0, '2026-12-01T00:07:00Z'),
		  ('g-skewed', 'kubernetes', 'PyTorchJob', 'skewed', 'ns', 'g-skewed', 0, '2026-12-01T00:08:00Z'),
		  ('g-spur', 'spur', '', 'moved', 'ns', 'g-spur', 0, '2026-12-01T00:09:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, gpu_allocated, created_at, start_time, end_time, updated_at) VALUES
		  -- Two nodes of 8, of which one was restarted after both had run for an hour.
		  ('a1', 'kubernetes', 'a-0', 'FAILED', 8, '2026-12-01T00:00:00Z', '2026-12-01T00:00:10Z', '2026-12-01T01:00:00Z', '2026-12-01T01:00:00Z'),
		  ('a2', 'kubernetes', 'a-1', 'RUNNING', 8, '2026-12-01T00:00:01Z', '2026-12-01T00:00:10Z', NULL, '2026-12-01T02:00:00Z'),
		  ('a3', 'kubernetes', 'a-0', 'RUNNING', 8, '2026-12-01T01:00:05Z', '2026-12-01T01:00:10Z', NULL, '2026-12-01T02:00:00Z'),
		  -- Ended with no end time: until its last update.
		  ('b1', 'kubernetes', 'b-0', 'FAILED', 4, '2026-12-01T00:00:00Z', NULL, NULL, '2026-12-01T00:30:00Z'),
		  ('b2', 'kubernetes', 'b-0', 'COMPLETED', 4, '2026-12-01T00:40:00Z', NULL, '2026-12-01T01:00:00Z', '2026-12-01T01:00:00Z'),
		  -- Created in the instant the one before it ended.
		  ('c1', 'kubernetes', 'c-0', 'FAILED', 8, '2026-12-01T00:00:00Z', NULL, '2026-12-01T01:00:00Z', '2026-12-01T01:00:00Z'),
		  ('c2', 'kubernetes', 'c-0', 'RUNNING', 8, '2026-12-01T01:00:00Z', NULL, NULL, '2026-12-01T01:00:00Z'),
		  ('d1', 'kubernetes', 'd-0', 'FAILED', 2, '2026-12-01T01:00:00Z', NULL, '2026-12-01T00:00:00Z', '2026-12-01T01:00:00Z'),
		  ('e1', 'kubernetes', 'e-0', 'PENDING', 1, '2026-12-01T00:00:00Z', NULL, NULL, '2026-12-01T00:00:00Z'),
		  ('f1', 'kubernetes', 'f-0', 'RUNNING', 8, '2026-12-01T00:00:00Z', NULL, NULL, '2026-12-01T00:00:00Z'),
		  ('h1', 'kubernetes', 'h-0', 'RUNNING', 0, '2026-12-01T00:00:00Z', NULL, NULL, '2026-12-01T00:00:00Z'),
		  -- The node's clock is behind: the new pod starts, by it, before the old one ended.
		  ('k1', 'kubernetes', 'k-0', 'FAILED', 8, '2026-12-01T09:00:00Z', '2026-12-01T09:00:01Z', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z'),
		  ('k2', 'kubernetes', 'k-0', 'RUNNING', 8, '2026-12-01T10:00:01Z', '2026-12-01T09:59:59Z', NULL, '2026-12-01T10:00:01Z'),
		  -- A Spur job moved twice: its earlier runs have no end.
		  ('7001:node-b', 'spur', 'moved:node-b', 'RUNNING', 8, '2026-12-01T02:00:00Z', '2026-12-01T02:00:00Z', NULL, '2026-12-01T02:00:00Z'),
		  ('7001:node-a', 'spur', 'moved:node-a', 'SUPERSEDED', 8, '2026-12-01T01:00:00Z', '2026-12-01T01:00:00Z', NULL, '2026-12-01T02:00:00Z'),
		  ('7001:node-b@1700000000', 'spur', 'moved:node-b', 'SUPERSEDED', 8, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z', NULL, '2026-12-01T01:00:00Z')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'a1', 'g-parallel'), ('kubernetes', 'a2', 'g-parallel'), ('kubernetes', 'a3', 'g-parallel'),
		  ('kubernetes', 'b1', 'g-restart'), ('kubernetes', 'b2', 'g-restart'),
		  ('kubernetes', 'c1', 'g-adjacent'), ('kubernetes', 'c2', 'g-adjacent'),
		  ('kubernetes', 'd1', 'g-backwards'), ('kubernetes', 'e1', 'g-pending'), ('kubernetes', 'f1', 'g-stored'),
		  ('kubernetes', 'h1', 'g-cpu'), ('kubernetes', 'k1', 'g-skewed'), ('kubernetes', 'k2', 'g-skewed'),
		  ('spur', '7001:node-b', 'g-spur'), ('spur', '7001:node-a', 'g-spur'), ('spur', '7001:node-b@1700000000', 'g-spur')`,
	)
	a := dbAPI(t, db)
	want := map[string]any{"g-parallel": 16.0, "g-restart": 4.0, "g-adjacent": 8.0, "g-backwards": 2.0, "g-pending": 1.0,
		"g-stored": 32.0, "g-cpu": 0.0, "g-none": 0.0, "g-skewed": 8.0, "g-spur": 8.0}
	got := map[string]any{}
	for _, it := range decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads?namespace=ns", CallerDebugAgent, ""))["items"].([]any) {
		item := it.(map[string]any)
		got[item["uid"].(string)] = item["gpu_request"]
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gpu_request of the list = %v, want %v", got, want)
	}
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/g-parallel", CallerDebugAgent, ""))
	if body["gpu_request"] != 16.0 {
		t.Errorf("gpu_request of one workload = %v, want 16", body["gpu_request"])
	}
}

// A row that stores no deletion was deleted when the last of its pods was, once every pod has ended
// and been deleted; a stored one is never replaced. The SaFE Workload of a deleted job, and an object
// that may outlive its pods, have none, nor does a database without pod_status derive any.
func TestDerivedDeletionOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB`,
		`ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS pod_status JSONB`,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, parent_uid, deleted_at, created_at) VALUES
		  ('x-deleted', 'kubernetes', 'PyTorchJob', 'deleted', 'ns', 'x-deleted', 's-1', NULL, '2026-12-01T00:00:00Z'),
		  ('x-restarted', 'kubernetes', 'PyTorchJob', 'restarted', 'ns', 'x-restarted', 's-1', NULL, '2026-12-01T00:01:00Z'),
		  ('x-finished', 'kubernetes', 'PyTorchJob', 'finished', 'ns', 'x-finished', 's-1', NULL, '2026-12-01T00:02:00Z'),
		  ('x-terminating', 'kubernetes', 'PyTorchJob', 'terminating', 'ns', 'x-terminating', 's-1', NULL, '2026-12-01T00:03:00Z'),
		  ('x-across', 'kubernetes', 'PyTorchJob', 'across', 'ns', 'x-across', 's-1', NULL, '2026-12-01T00:04:00Z'),
		  ('x-before', 'kubernetes', 'PyTorchJob', 'before', 'ns', 'x-before', 's-1', NULL, '2026-12-01T00:05:00Z'),
		  ('x-stored', 'kubernetes', 'Workload', 'stored', 'ns', 'x-stored', 's-1', '2026-12-01T09:00:00Z', '2026-12-01T00:06:00Z'),
		  ('x-none', 'kubernetes', 'PyTorchJob', 'none', 'ns', 'x-none', 's-1', NULL, '2026-12-01T00:07:00Z'),
		  ('x-seen', 'kubernetes', 'PyTorchJob', 'seen', 'ns', 'x-seen', 's-1', NULL, '2026-12-01T00:08:00Z')`,
		// A preempted job, whose SaFE Workload waits to be dispatched again: as telemetry-gateway writes the
		// two rows, and as SaFE pushes the Workload, here one with a parent.
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, parent_uid, origin, phase, created_at) VALUES
		  ('x-preempted', 'kubernetes', 'PyTorchJob', 'preempted', 'ns', 'x-queued', 'x-queued', '', '', '2026-12-01T00:09:00Z'),
		  ('x-queued', 'kubernetes', 'PyTorchJob', 'preempted', 'ns', 'x-queued', NULL, '', '', '2026-12-01T00:09:00Z'),
		  ('x-pushed', 'kubernetes', 'Job', 'pushed', 'ns', 's-1', 's-1', 'primus-safe', 'Pending', '2026-12-01T00:10:00Z'),
		  ('x-scaled', 'kubernetes', 'Deployment', 'scaled', 'ns', 's-1', 's-1', '', '', '2026-12-01T00:11:00Z')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, end_time, pod_status) VALUES
		  ('xi1', 'kubernetes', 'i-0', 'FAILED', '2026-12-01T01:00:00Z', '{"deletion":{"requested_at":"2026-12-01T02:00:00Z","phase":"Running"}}')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'xi1', 'x-preempted'), ('kubernetes', 'xi1', 'x-queued'), ('kubernetes', 'xi1', 'x-pushed'), ('kubernetes', 'xi1', 'x-scaled')`,
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, end_time, pod_status) VALUES
		  ('xa1', 'kubernetes', 'a-0', 'COMPLETED', '2026-12-01T01:00:00Z', '{"deletion":{"requested_at":"2026-12-01T02:00:00Z","phase":"Succeeded"}}'),
		  ('xa2', 'kubernetes', 'a-1', 'CANCELLED', NULL, '{"deletion":{"requested_at":"2026-12-01T02:00:01Z","phase":"Running"}}'),
		  ('xb1', 'kubernetes', 'b-0', 'FAILED', '2026-12-01T01:00:00Z', '{"deletion":{"requested_at":"2026-12-01T01:00:00Z","phase":"Failed"}}'),
		  ('xb2', 'kubernetes', 'b-0', 'RUNNING', NULL, '{"scheduled":{"reason":"Scheduled"}}'),
		  ('xc1', 'kubernetes', 'c-0', 'COMPLETED', '2026-12-01T01:00:00Z', '{"scheduled":{"reason":"Scheduled"}}'),
		  ('xd1', 'kubernetes', 'd-0', 'RUNNING', NULL, '{"deletion":{"requested_at":"2026-12-01T01:00:00Z","phase":"Running"}}'),
		  -- One pod gone before telemetry-gateway listed the pods, and one it saw deleted.
		  ('xe1', 'kubernetes', 'e-0', 'FAILED', '2026-12-01T01:00:00Z', NULL),
		  ('xe2', 'kubernetes', 'e-0', 'FAILED', '2026-12-01T03:00:00Z', '{"deletion":{"requested_at":"2026-12-01T04:00:00Z","phase":"Failed"}}'),
		  ('xf1', 'kubernetes', 'f-0', 'FAILED', '2026-12-01T01:00:00Z', NULL),
		  ('xg1', 'kubernetes', 'g-0', 'FAILED', '2026-12-01T01:00:00Z', '{"deletion":{"requested_at":"2026-12-01T02:00:00Z","phase":"Failed"}}')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'xa1', 'x-deleted'), ('kubernetes', 'xa2', 'x-deleted'), ('kubernetes', 'xb1', 'x-restarted'), ('kubernetes', 'xb2', 'x-restarted'),
		  ('kubernetes', 'xc1', 'x-finished'), ('kubernetes', 'xd1', 'x-terminating'), ('kubernetes', 'xe1', 'x-across'), ('kubernetes', 'xe2', 'x-across'),
		  ('kubernetes', 'xf1', 'x-before'), ('kubernetes', 'xg1', 'x-stored')`,
		// One pod deleted, and one telemetry-gateway saw but has no status or deletion of.
		`INSERT INTO workload_instances (instance_id, infra_type, name, state, end_time, pod_status, containers) VALUES
		  ('xh1', 'kubernetes', 'h-0', 'FAILED', '2026-12-01T01:00:00Z', '{"deletion":{"requested_at":"2026-12-01T02:00:00Z","phase":"Failed"}}', '[{"name":"main"}]'),
		  ('xh2', 'kubernetes', 'h-1', 'FAILED', '2026-12-01T01:00:00Z', NULL, '[{"name":"main"}]')`,
		`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'xh1', 'x-seen'), ('kubernetes', 'xh2', 'x-seen')`,
	)
	a := dbAPI(t, db)
	deletions := func() map[string]any {
		t.Helper()
		out := map[string]any{}
		rec := send(t, a, http.MethodGet, "/dataplane/v1/workloads?namespace=ns", CallerDebugAgent, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		for _, it := range decode(t, rec)["items"].([]any) {
			item := it.(map[string]any)
			if at, ok := item["deleted_at"]; ok {
				out[item["uid"].(string)] = at
			}
		}
		return out
	}
	want := map[string]any{"x-deleted": "2026-12-01T02:00:01.000Z", "x-across": "2026-12-01T04:00:00.000Z", "x-stored": "2026-12-01T09:00:00.000Z",
		"x-preempted": "2026-12-01T02:00:00.000Z"}
	if got := deletions(); !reflect.DeepEqual(got, want) {
		t.Errorf("deleted_at = %v, want %v", got, want)
	}
	body := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/x-deleted", CallerDebugAgent, ""))
	if body["deleted_at"] != "2026-12-01T02:00:01.000Z" {
		t.Errorf("deleted_at of one workload = %v", body["deleted_at"])
	}

	seedDB(t, db, `ALTER TABLE workload_instances DROP COLUMN pod_status`)
	a = dbAPI(t, db)
	if got := deletions(); !reflect.DeepEqual(got, map[string]any{"x-stored": "2026-12-01T09:00:00.000Z"}) {
		t.Errorf("deleted_at without pod_status = %v", got)
	}
}

// The training points of a SaFE workload are stored under its SaFE uid, which telemetry-gateway
// puts on the log lines it forwards and the collector's inference scraper takes as the root, while
// its id resolves to the cluster object. Both routes read them, by the SaFE id, the object's uid and
// the SaFE uid alike, and a source in another case; another workload's points stay out.
func TestTrainingRoutesReadTheSaFEUIDOnPostgres(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid, labels, origin, created_at) VALUES
		  ('safe-uid-S', 'kubernetes', 'PyTorchJob', 'sft-abc', 'team-a', NULL, 'safe-uid-S', NULL, 'primus-safe', '2026-12-09T05:59:00Z'),
		  ('cluster-uid-X', 'kubernetes', 'PyTorchJob', 'sft-abc', 'team-a', 'safe-uid-S', 'safe-uid-S',
		   '{"primus-safe.workload.id":"sft-abc","primus-safe.workload.uid":"safe-uid-S"}', '', '2026-12-09T06:00:00Z'),
		  ('other-uid', 'kubernetes', 'PyTorchJob', 'other', 'team-a', NULL, 'other-uid', NULL, '', '2026-12-09T06:00:00Z')`,
		`INSERT INTO training_performance (workload_id, node_name, data_source, iteration, serial, performance, created_at) VALUES
		  ('safe-uid-S', 'node-01', 'log', 1, 0, '{"lm_loss":2.5}', '2026-12-09T06:05:00Z'),
		  ('safe-uid-S', 'node-01', 'log', 2, 0, '{"lm_loss":2.4}', '2026-12-09T06:06:00Z'),
		  ('safe-uid-S', 'node-01', 'log', 3, 0, '{"lm_loss":2.3}', '2026-12-09T06:07:00Z'),
		  ('other-uid', 'node-02', 'log', 1, 0, '{"lm_loss":9}', '2026-12-09T06:05:00Z')`,
	)
	a := dbAPI(t, db)
	for _, key := range []string{"sft-abc", "cluster-uid-X", "safe-uid-S"} {
		metrics := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/"+key+"/training/metrics", CallerDebugAgent, ""))
		sources := metrics["sources"].([]any)
		if len(sources) != 1 || sources[0].(map[string]any)["points"] != float64(3) {
			t.Errorf("%s: sources = %v", key, sources)
		}
		points := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/"+key+"/training/points?source=LOG", CallerDebugAgent, ""))
		if items := points["items"].([]any); len(items) != 3 || items[0].(map[string]any)["iteration"] != float64(1) {
			t.Errorf("%s: points = %v", key, items)
		}
	}
	newest := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/sft-abc/training/points?order=desc&limit=1", CallerDebugAgent, ""))
	items := newest["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["iteration"] != float64(3) || newest["continue"] == "" {
		t.Errorf("newest = %v", newest)
	}
	older := decode(t, send(t, a, http.MethodGet, "/dataplane/v1/workloads/sft-abc/training/points?order=desc&limit=5&continue="+newest["continue"].(string), CallerDebugAgent, ""))
	if items := older["items"].([]any); len(items) != 2 || items[0].(map[string]any)["iteration"] != float64(2) {
		t.Errorf("older = %v", older)
	}
}

// Each uid of a page is read from idx_tp_workload_iteration in order up to the limit, so a page is a
// range of that index for every uid, not a sort of every point of the workload.
func TestTrainingPointsPageReadsEachUidFromTheIndex(t *testing.T) {
	db := postgresDB(t)
	seedDB(t, db,
		`INSERT INTO training_performance (workload_id, data_source, iteration, serial, performance)
		 SELECT uid, 'log', g, 0, jsonb_build_object('loss', g) FROM unnest(ARRAY['plan-a', 'plan-b']) AS uid, generate_series(1, 2000) AS g`,
		`ANALYZE training_performance`)
	uids := pq.Array([]string{"plan-a", "plan-b"})
	for _, tc := range []struct {
		metrics, desc bool
	}{{false, false}, {false, true}, {true, false}, {true, true}} {
		args := []any{uids, 1000, 1, 100}
		if tc.metrics {
			args = []any{uids, pq.Array([]string{"loss"}), 1000, 1, 100}
		}
		var raw []byte
		if err := db.QueryRow("EXPLAIN (FORMAT JSON) "+trainingPointsQuery(false, tc.metrics, true, tc.desc), args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
			t.Fatalf("plan %s: %v", raw, err)
		}
		want := "Forward"
		if tc.desc {
			want = "Backward"
		}
		if got := limitedIndexScans(plans[0].Plan); got != want || hasNode(plans[0].Plan, "Bitmap Heap Scan") {
			t.Errorf("metrics=%v desc=%v: the LATERAL's Limit reads the index %q, want an Index Scan %s right under it:\n%s",
				tc.metrics, tc.desc, got, want, raw)
		}
	}
}

// planNode is a node of an EXPLAIN (FORMAT JSON) plan.
type planNode struct {
	NodeType  string     `json:"Node Type"`
	IndexName string     `json:"Index Name"`
	Direction string     `json:"Scan Direction"`
	Plans     []planNode `json:"Plans"`
}

// limitedIndexScans returns the direction of the Index Scans of idx_tp_workload_iteration that a Limit
// reads directly, with no Sort between: one direction when every such scan has it, "" when there is
// none or a scan of the index is read otherwise.
func limitedIndexScans(n planNode) string {
	direction, other := "", false
	var walk func(n planNode, parent string)
	walk = func(n planNode, parent string) {
		if n.IndexName == "idx_tp_workload_iteration" {
			if n.NodeType != "Index Scan" || parent != "Limit" || (direction != "" && direction != n.Direction) {
				other = true
			}
			direction = n.Direction
		}
		for _, child := range n.Plans {
			walk(child, n.NodeType)
		}
	}
	walk(n, "")
	if other {
		return ""
	}
	return direction
}

func hasNode(n planNode, nodeType string) bool {
	if n.NodeType == nodeType {
		return true
	}
	for _, child := range n.Plans {
		if hasNode(child, nodeType) {
			return true
		}
	}
	return false
}

// latest=true answers the newest firing of each alert with its count in the range, on Postgres, and a fingerprint
// prefix finds the alert.
func TestLatestAlertsOnPostgres(t *testing.T) {
	db := postgresDB(t)
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	seedDB(t, db, `INSERT INTO alert_events (alert_name, severity, status, source, node_name, fingerprint, fired_at, resolved_at, last_seen) VALUES
	  ('GPUHang', 'critical', 'resolved', 'metric', 'n1', '`+a+`', NOW() - INTERVAL '3 hours', NOW() - INTERVAL '2 hours', NOW() - INTERVAL '2 hours'),
	  ('GPUHang', 'critical', 'firing', 'metric', 'n1', '`+a+`', NOW() - INTERVAL '1 hour', NULL, NOW()),
	  ('DiskFull', 'warning', 'resolved', 'log', 'n2', '`+b+`', NOW() - INTERVAL '5 hours', NOW() - INTERVAL '4 hours', NOW() - INTERVAL '4 hours'),
	  ('Legacy', 'info', 'firing', 'metric', 'n3', NULL, NOW(), NULL, NOW())`)
	api := dbAPI(t, db)
	body := decode(t, send(t, api, http.MethodGet, "/dataplane/v1/alerts?latest=true", CallerSaFEAPIServer, ""))
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items %v", items)
	}
	first, second := items[0].(map[string]any), items[1].(map[string]any)
	if first["alert_name"] != "GPUHang" || first["status"] != "firing" || first["firings"] != float64(2) ||
		second["alert_name"] != "DiskFull" || second["firings"] != float64(1) {
		t.Errorf("items %v", items)
	}
	body = decode(t, send(t, api, http.MethodGet, "/dataplane/v1/alerts?latest=true&status=resolved&fingerprint="+a[:16], CallerSaFEAPIServer, ""))
	if n := len(body["items"].([]any)); n != 0 {
		t.Errorf("the latest firing of GPUHang is firing, yet %d resolved", n)
	}
	body = decode(t, send(t, api, http.MethodGet, "/dataplane/v1/alerts?fingerprint="+a[:16], CallerSaFEAPIServer, ""))
	if n := len(body["items"].([]any)); n != 2 {
		t.Errorf("%d firings of GPUHang by prefix", n)
	}
}

// A fingerprint prefix is looked up as a range, which the (fingerprint, status) index serves whatever the database's
// collation, as LIKE would only under C.
func TestAlertFingerprintPrefixReadsTheIndex(t *testing.T) {
	db := postgresDB(t)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := conn.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) SELECT id FROM alert_events WHERE fingerprint >= $1 AND fingerprint < $2`,
		"abababababababab", "ababababababababg").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "idx_ae_fingerprint_status") {
		t.Errorf("the prefix range does not read idx_ae_fingerprint_status:\n%s", raw)
	}
}

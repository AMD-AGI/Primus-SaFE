/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

// servingWorkload stores a running inference workload whose one pod at 127.0.0.1 serves on port,
// with the given intent.
func servingWorkload(t *testing.T, sqlDB *sql.DB, uid, status string, intent IntentResult) {
	t.Helper()
	result, _ := json.Marshal(intent)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace) VALUES ($1, 'kubernetes', 'Deployment', $1, 'team-a')`, []any{uid}},
		{`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, ip, command)
		  VALUES ($1 || '-pod', 'kubernetes', $1 || '-0', 'team-a', 'RUNNING', '127.0.0.1', 'python -m sglang.launch_server --disaggregation-mode prefill')`, []any{uid}},
		{`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', $1 || '-pod', $1)`, []any{uid}},
		{`INSERT INTO workload_intent (workload_id, result, status) VALUES ($1, $2, $3)`, []any{uid, result, status}},
	} {
		if _, err := sqlDB.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func servingPort(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScraperSyncsTargetsFromIntentAndStoresTheirMetrics(t *testing.T) {
	sqlDB := dbtest.Open(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "# TYPE vllm:num_requests_running gauge\nvllm:num_requests_running 3\n"+
				"# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc 0.5\n")
		case "/v1/workers":
			fmt.Fprint(w, `{"workers":[{"url":"p0","disagg_mode":"prefill","status":"active"},{"url":"d0","disagg_mode":"decode","status":"active"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	port := servingPort(t, srv)

	servingWorkload(t, sqlDB, "infer-1", "confirmed", IntentResult{
		Category:  CategoryInference,
		Inference: &InferenceDetail{ServingFramework: "vLLM", Port: port, Topology: InferenceTopologyPD},
		Collection: &CollectionPlan{
			Discovery: []DiscoveryCollection{{Kind: DiscoveryKindPDWorkers, Port: port}},
			Logs:      []LogCollection{{Patterns: []LogPattern{{Name: "Router-Down", Match: "router (is )?down"}, {Name: "", Match: "x"}}}},
		},
	})
	servingWorkload(t, sqlDB, "train-1", "confirmed", IntentResult{Category: "pre_training", Inference: &InferenceDetail{Port: port}})
	servingWorkload(t, sqlDB, "pending-1", "pending", IntentResult{Category: CategoryInference, Inference: &InferenceDetail{Port: port}})
	servingWorkload(t, sqlDB, "noport-1", "analyzing", IntentResult{Category: CategoryServing, Inference: &InferenceDetail{ServingFramework: "custom"}})
	// A framework without mappings and a plan without names; a plan reaching outside the pod and its
	// namespace; an intent recorded on a child workload rather than the root.
	servingWorkload(t, sqlDB, "custom-1", "confirmed", IntentResult{Category: CategoryInference, Inference: &InferenceDetail{ServingFramework: "custom", Port: port}})
	servingWorkload(t, sqlDB, "outside-1", "confirmed", IntentResult{Category: CategoryInference, Inference: &InferenceDetail{ServingFramework: "vllm"},
		Collection: &CollectionPlan{Metrics: []MetricCollection{{Host: "metadata.example.com", Port: 80, Path: "/metrics"}}}})
	servingWorkload(t, sqlDB, "child-1", "confirmed", IntentResult{Category: CategoryInference, Inference: &InferenceDetail{ServingFramework: "vllm", Port: port}})
	if _, err := sqlDB.Exec(`UPDATE workload SET root_uid = 'infer-1', parent_uid = 'infer-1' WHERE uid = 'child-1'`); err != nil {
		t.Fatal(err)
	}

	perfDB := performance.NewDB(sqlDB)
	s := NewScraper(sqlDB, perfDB, 10*time.Millisecond, 2*time.Second)
	s.IntentTargets = true
	s.SyncTargetsFromDB(context.Background())
	if len(s.targets) != 1 {
		t.Fatalf("targets %v, want only infer-1's", s.targets)
	}
	var patterns int
	var touched time.Time
	if err := sqlDB.QueryRow(`SELECT COUNT(*), MAX(updated_at) FROM training_log_pattern WHERE source = 'inference-intent' AND event_subtype = 'inference_router_down'`).
		Scan(&patterns, &touched); err != nil || patterns != 1 {
		t.Errorf("synced log patterns %d, %v", patterns, err)
	}
	// An operator disables the pattern: the next sync leaves it so, and leaves its updated_at.
	if _, err := sqlDB.Exec(`UPDATE training_log_pattern SET enabled = FALSE WHERE source = 'inference-intent'`); err != nil {
		t.Fatal(err)
	}
	s.SyncTargetsFromDB(context.Background())
	var enabled bool
	var after time.Time
	if err := sqlDB.QueryRow(`SELECT enabled, updated_at FROM training_log_pattern WHERE source = 'inference-intent'`).Scan(&enabled, &after); err != nil ||
		enabled || !after.Equal(touched) {
		t.Errorf("after a second sync: enabled %v, updated_at %v (was %v), %v", enabled, after, touched, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Start(ctx)
		close(done)
	}()
	var raw []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := sqlDB.QueryRow(`SELECT performance FROM training_performance WHERE workload_id = 'infer-1' AND data_source = 'inference' LIMIT 1`).Scan(&raw)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no inference point stored: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Read while the loop runs: the export comes before the write, so the samples are there once the
	// point is stored, and a scrape that the cancel cuts off would clear them.
	rec := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	cancel()
	<-done
	if !strings.Contains(rec.Body.String(), `inference_batch_size{`) || !strings.Contains(rec.Body.String(), `workload_uid="infer-1"`) {
		t.Errorf("exported metrics:\n%s", rec.Body.String())
	}
	var perf map[string]float64
	_ = json.Unmarshal(raw, &perf)
	if perf["inference_batch_size"] != 3 || perf["inference_kv_cache_utilization"] != 0.5 ||
		perf["inference_pd_prefill_workers"] != 1 || perf["inference_pd_ready"] != 1 {
		t.Errorf("performance %v", perf)
	}

	// The workload ends: its target and exported series go.
	if _, err := sqlDB.Exec(`UPDATE workload_instances SET state = 'COMPLETED'`); err != nil {
		t.Fatal(err)
	}
	s.SyncTargetsFromDB(context.Background())
	rec = httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if len(s.targets) != 0 || strings.Contains(rec.Body.String(), `workload_uid="infer-1"`) {
		t.Errorf("after the end: targets %v, metrics %s", s.targets, rec.Body.String())
	}
}

// annotatedWorkload stores a running root workload, its child object and the child's one pod at
// 127.0.0.1, whose instance row carries annotations, the dispatched object's.
func annotatedWorkload(t *testing.T, sqlDB *sql.DB, uid, annotations string) {
	t.Helper()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace) VALUES ($1, 'kubernetes', 'Deployment', $1, 'team-a')`, []any{uid}},
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid)
		  VALUES ($1 || '-rs', 'kubernetes', 'ReplicaSet', $1 || '-rs', 'team-a', $1, $1)`, []any{uid}},
		{`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, ip, annotations)
		  VALUES ($1 || '-pod', 'kubernetes', $1 || '-0', 'team-a', 'RUNNING', '127.0.0.1', $2::jsonb)`, []any{uid, annotations}},
		{`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid)
		  VALUES ('kubernetes', $1 || '-pod', $1), ('kubernetes', $1 || '-pod', $1 || '-rs')`, []any{uid}},
	} {
		if _, err := sqlDB.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
}

func TestScraperTakesTheAnnotatedWorkloadsFirst(t *testing.T) {
	sqlDB := dbtest.Open(t)
	annotatedWorkload(t, sqlDB, "serve-1", `{"primus-safe.inference.framework":"vLLM","primus-safe.inference.port":"9001"}`)
	annotatedWorkload(t, sqlDB, "serve-2", `{"primus-safe.inference.framework":"sglang","primus-safe.inference.port":"x"}`)
	annotatedWorkload(t, sqlDB, "plain-1", `{"other":"x"}`)
	annotatedWorkload(t, sqlDB, "odd-1", `{"primus-safe.inference.framework":"custom","primus-safe.inference.port":"9002"}`)
	// serve-1 is also in workload_intent, with another port: the annotation wins.
	if _, err := sqlDB.Exec(`INSERT INTO workload_intent (workload_id, result, status) VALUES ('serve-1', $1, 'confirmed')`,
		`{"category":"inference","inference":{"serving_framework":"vllm","port":8000}}`); err != nil {
		t.Fatal(err)
	}
	servingWorkload(t, sqlDB, "intent-1", "confirmed", IntentResult{Category: CategoryInference,
		Inference: &InferenceDetail{ServingFramework: "tgi", Port: 8080}})

	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, time.Second)
	s.SyncTargetsFromDB(context.Background())
	urls := map[string]string{}
	for _, target := range s.targets {
		urls[target.WorkloadUID] = string(target.Framework) + " " + target.MetricsURL
	}
	want := map[string]string{
		"serve-1": "vllm http://127.0.0.1:9001/metrics",
		"serve-2": "sglang http://127.0.0.1:8000/metrics",
	}
	if len(urls) != len(want) || urls["serve-1"] != want["serve-1"] || urls["serve-2"] != want["serve-2"] {
		t.Errorf("without intent targets: %v, want %v", urls, want)
	}

	s.IntentTargets = true
	s.SyncTargetsFromDB(context.Background())
	urls = map[string]string{}
	for _, target := range s.targets {
		urls[target.WorkloadUID] = string(target.Framework) + " " + target.MetricsURL
	}
	if len(urls) != 3 || urls["serve-1"] != want["serve-1"] || urls["intent-1"] != "tgi http://127.0.0.1:8080/metrics" {
		t.Errorf("with intent targets: %v", urls)
	}

	// The intent table going away keeps the targets.
	if _, err := sqlDB.Exec(`DROP TABLE workload_intent CASCADE`); err != nil {
		t.Fatal(err)
	}
	s.SyncTargetsFromDB(context.Background())
	if len(s.targets) != 3 {
		t.Errorf("a failed intent query changed the targets: %v", s.targets)
	}
}

func TestScraperSurvivesAnUnreachableTargetAndAFailedQuery(t *testing.T) {
	sqlDB := dbtest.Open(t)
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 200*time.Millisecond)
	s.addTarget(&Target{WorkloadUID: "w", InstanceID: "i", Framework: FrameworkVLLM, MetricsURL: "http://127.0.0.1:1/metrics"})
	s.addTarget(&Target{WorkloadUID: "w", InstanceID: "j", Framework: FrameworkVLLM, MetricsURL: "://bad"})
	s.scrapeAll(context.Background())
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_performance`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d points from unreachable targets, %v", n, err)
	}

	_ = sqlDB.Close()
	s.SyncTargetsFromDB(context.Background())
	if len(s.targets) != 2 {
		t.Error("a failed query dropped the targets")
	}
}

// A target knows its workload's pods by serving role, so the PD discovery of an Infera prefill pod asks
// the router pod itself, by address.
func TestSyncGivesTargetsThePodsOfTheirRoles(t *testing.T) {
	sqlDB := dbtest.Open(t)
	result, _ := json.Marshal(IntentResult{Category: CategoryInference,
		Inference: &InferenceDetail{ServingFramework: "infera", Port: 30000, Topology: InferenceTopologyPD}})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workload (uid, infra_type, kind, name, namespace) VALUES ('pd-1', 'kubernetes', 'Deployment', 'pd-1', 'team-a')`, nil},
		{`INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, ip, command) VALUES
		  ('pd-1-router', 'kubernetes', 'pd-1-role0-0', 'team-a', 'RUNNING', '127.0.0.2', 'python -m infera.server --port 8000'),
		  ('pd-1-prefill', 'kubernetes', 'pd-1-role1-0', 'team-a', 'RUNNING', '127.0.0.3', 'python -m sglang.launch_server --disaggregation-mode prefill')`, nil},
		{`INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		  ('kubernetes', 'pd-1-router', 'pd-1'), ('kubernetes', 'pd-1-prefill', 'pd-1')`, nil},
		{`INSERT INTO workload_intent (workload_id, result, status) VALUES ('pd-1', $1, 'confirmed')`, []any{result}},
	} {
		if _, err := sqlDB.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, time.Second)
	s.IntentTargets = true
	s.SyncTargetsFromDB(context.Background())
	var prefill *Target
	for _, target := range s.targets {
		if target.Labels["role"] == "prefill" {
			prefill = target
		}
	}
	if prefill == nil || len(s.targets) != 2 {
		t.Fatalf("targets %v", s.targets)
	}
	if prefill.RoleIPs["router"] != "127.0.0.2" || len(prefill.Discovery) != 1 {
		t.Fatalf("prefill target: roles %v, discovery %+v", prefill.RoleIPs, prefill.Discovery)
	}
	if host, err := discoveryHost(prefill, prefill.Discovery[0]); err != nil || host != "127.0.0.2" {
		t.Errorf("discovery host %q, %v", host, err)
	}
}

// The retention deletes the inference rows older than Retention, and nothing else.
func TestRetentionDeletesOldInferenceRows(t *testing.T) {
	sqlDB := dbtest.Open(t)
	if _, err := sqlDB.Exec(`INSERT INTO training_performance (workload_id, data_source, iteration, serial, performance, created_at)
		SELECT 'w', 'inference', i, 1, '{}'::jsonb, NOW() - INTERVAL '8 days' FROM generate_series(1, 25) i
		UNION ALL SELECT 'w', 'inference', 100, 1, '{}'::jsonb, NOW() - INTERVAL '1 day'
		UNION ALL SELECT 'w', 'log', 1, 1, '{}'::jsonb, NOW() - INTERVAL '30 days'`); err != nil {
		t.Fatal(err)
	}
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, time.Second)
	s.Retention = 7 * 24 * time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.RunRetention(ctx)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var rows []string
		r, err := sqlDB.Query(`SELECT data_source || '/' || iteration FROM training_performance ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
			var s string
			_ = r.Scan(&s)
			rows = append(rows, s)
		}
		_ = r.Close()
		if strings.Join(rows, ",") == "inference/100,log/1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rows after the retention: %v", rows)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	_ = sqlDB.Close()
	if _, err := s.pruneRows(context.Background()); err == nil {
		t.Error("a delete on a closed database succeeded")
	}
}

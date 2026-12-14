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

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/training-collector/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/training-collector/pkg/performance"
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
				"# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc 50\n")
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

	perfDB := performance.NewDB(sqlDB)
	s := NewScraper(sqlDB, perfDB, 10*time.Millisecond, 2*time.Second)
	s.SyncTargetsFromDB(context.Background())
	if len(s.targets) != 1 {
		t.Fatalf("targets %v, want only infer-1's", s.targets)
	}
	var patterns int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_log_pattern WHERE source = 'inference-intent' AND event_subtype = 'inference_router_down'`).Scan(&patterns); err != nil || patterns != 1 {
		t.Errorf("synced log patterns %d, %v", patterns, err)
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
	cancel()
	<-done
	var perf map[string]float64
	_ = json.Unmarshal(raw, &perf)
	if perf["inference_batch_size"] != 3 || perf["inference_kv_cache_utilization"] != 0.5 ||
		perf["inference_pd_prefill_workers"] != 1 || perf["inference_pd_ready"] != 1 {
		t.Errorf("performance %v", perf)
	}

	rec := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), `inference_batch_size{`) || !strings.Contains(rec.Body.String(), `workload_uid="infer-1"`) {
		t.Errorf("exported metrics:\n%s", rec.Body.String())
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

func TestScraperSurvivesAnUnreachableTargetAndAFailedQuery(t *testing.T) {
	sqlDB := dbtest.Open(t)
	s := NewScraper(sqlDB, performance.NewDB(sqlDB), time.Hour, 200*time.Millisecond)
	s.RegisterTarget(&Target{WorkloadUID: "w", InstanceID: "i", Framework: FrameworkVLLM, MetricsURL: "http://127.0.0.1:1/metrics"})
	s.RegisterTarget(&Target{WorkloadUID: "w", InstanceID: "j", Framework: FrameworkVLLM, MetricsURL: "://bad"})
	s.scrapeAll(context.Background())
	var n int
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM training_performance`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d points from unreachable targets, %v", n, err)
	}
	s.RemoveTarget("w")
	if len(s.targets) != 0 {
		t.Errorf("targets %v after removal", s.targets)
	}

	_ = sqlDB.Close()
	s.RegisterTarget(&Target{WorkloadUID: "kept", InstanceID: "k"})
	s.SyncTargetsFromDB(context.Background())
	if len(s.targets) != 1 {
		t.Error("a failed query dropped the targets")
	}
}

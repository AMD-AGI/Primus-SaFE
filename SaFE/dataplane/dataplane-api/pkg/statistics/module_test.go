/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

func TestNewRejectsAConfigurationTheModuleWouldMisread(t *testing.T) {
	cases := map[string]func(*Config){
		"no namespace":           func(c *Config) { c.Namespace = "" },
		"no lease name":          func(c *Config) { c.LeaseName = "" },
		"no windows ConfigMap":   func(c *Config) { c.WindowsConfigMap = "" },
		"a zero interval":        func(c *Config) { c.Interval = 0 },
		"a negative step":        func(c *Config) { c.Step = -time.Minute },
		"a step of part seconds": func(c *Config) { c.Step = 1500 * time.Millisecond },
		"a step not dividing an hour": func(c *Config) {
			c.Step = 7 * time.Second
		},
		"no write concurrency":     func(c *Config) { c.WriteConcurrency = 0 },
		"a metric name with space": func(c *Config) { c.Metrics.Window = "gfx activity" },
		"a label name with a dash": func(c *Config) { c.Metrics.WorkloadUIDLabel = "workload-uid" },
	}
	for name, mutate := range cases {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := New(cfg, nil, nil, nil, nil, prometheus.NewRegistry()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(testConfig(), nil, nil, nil, nil, prometheus.NewRegistry()); err != nil {
		t.Errorf("the test configuration: %v", err)
	}
}

func TestGroupByLabelSkipsNodesWithoutIt(t *testing.T) {
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{"ws": "a"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n2"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n3", Labels: map[string]string{"ws": "a"}}},
	}
	if got := groupByLabel(nodes, "ws"); !reflect.DeepEqual(got, map[string][]string{"a": {"n1", "n3"}}) {
		t.Errorf("groups = %v", got)
	}
}

// vmAnswering answers an instant query with value and a range query with one series of n1.
func vmAnswering(value float64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/query") {
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[%d,"%g"]}]}}`,
				hour0.Unix(), value)
			return
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"node":"n1","gpu_id":"0"},"values":[[%d,"%g"]]}]}}`,
			hour0.Unix(), value)
	})
}

// TestTheModuleRunsEveryJobWhileItLeads runs the module against a fake cluster until each job has
// written once.
func TestTheModuleRunsEveryJobWhileItLeads(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	srv := httptest.NewServer(vmAnswering(33))
	t.Cleanup(srv.Close)
	ready := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue}
	kube := k8sfake.NewSimpleClientset(&corev1.Node{ //nolint:staticcheck
		ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{DefaultConfig().WorkspaceNodeLabel: "team-a"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{ready}},
	})
	m, err := New(testConfig(), db, vmclient.New(srv.URL), kube, newAMDFake(), prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	m.timing = fastElection
	m.now = func() time.Time { return hour0.Add(time.Hour + 5*time.Minute) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	count := func(query string, args ...any) int {
		var n int
		if err := db.QueryRow(query, args...).Scan(&n); err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		return n
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		cache := count(`SELECT COUNT(*) FROM gpu_util_cache WHERE workload_id = 'w1'`)
		overview := count(`SELECT COUNT(*) FROM cluster_overview_cache`)
		workspace := count(`SELECT COUNT(*) FROM gpu_hourly_stats WHERE dimension_type = 'workspace' AND dimension_value = 'team-a'`)
		nodes := count(`SELECT COUNT(*) FROM node_statistic WHERE node_name = 'n1'`)
		if cache == len(cacheWindows) && overview == 1 && workspace == 1 && nodes == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("after 30s: cache %d, overview %d, workspace hours %d, node statistics %d", cache, overview, workspace, nodes)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := testutil.ToFloat64(m.metrics.leader); got != 1 {
		t.Errorf("leader = %v while running the jobs", got)
	}
	if v := count(`SELECT COUNT(*) FROM gpu_util_cache WHERE workload_id = 'w1' AND utilization = 33`); v != len(cacheWindows) {
		t.Errorf("%d cache levels hold the instant value", v)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the module did not stop")
	}
	if got := testutil.ToFloat64(m.metrics.leader); got != 0 {
		t.Errorf("leader = %v after stopping", got)
	}
}

func TestTheCacheSkipsWhatItCannotRead(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	job := &cacheJob{cfg: testConfig(), store: &store{db: db}, vm: vmclient.New(srv.URL), metrics: newMetrics(prometheus.NewRegistry())}
	job.refresh(context.Background(), cacheWindows[1])
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM gpu_util_cache`).Scan(&n); err != nil || n != 0 {
		t.Errorf("cache rows = %d, %v; an empty answer is not a value", n, err)
	}
	if got := job.query(cacheWindows[0], "w1"); got != `avg(workload_gpu_utilization{workload_uid="w1"})` {
		t.Errorf("realtime query = %s", got)
	}
	if got := job.query(cacheWindows[2], "w1"); !strings.Contains(got, "[6h]") {
		t.Errorf("6h query = %s", got)
	}
	if got := promDuration(90 * time.Second); got != "90s" {
		t.Errorf("promDuration = %s", got)
	}

	db.Close()
	job.refresh(context.Background(), cacheWindows[0])
	if got := testutil.ToFloat64(job.metrics.jobErrors.WithLabelValues(jobCache)); got != 1 {
		t.Errorf("job errors = %v after the database went away", got)
	}
}

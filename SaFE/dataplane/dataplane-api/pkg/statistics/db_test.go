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
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

var hour0 = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

// seed is a cluster with two nodes of 8 GPUs, n1 in workspace team-a, and the SaFE workload w1 of
// team-a running 8 GPUs on n1 since an hour before hour0.
func seed(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, node := range []string{"n1", "n2"} {
		for i := 0; i < 8; i++ {
			exec(t, db, `INSERT INTO device (node_name, device_type, address, status) VALUES ($1, 'gpu', $2, 'active')`, node, fmt.Sprintf("gpu-%d", i))
		}
	}
	exec(t, db, `INSERT INTO device (node_name, device_type, address, status) VALUES ('n3', 'gpu', 'gpu-0', 'inactive')`)
	exec(t, db, `INSERT INTO workload (uid, infra_type, kind, name, namespace, root_uid, origin) VALUES
		('w1', 'kubernetes', 'Workload', 'train-x7k2p', 'team-a', 'w1', 'primus-safe'),
		('c1', 'kubernetes', 'PyTorchJob', 'train-x7k2p', 'team-a', 'w1', '')`)
	exec(t, db, `UPDATE workload SET parent_uid = 'w1' WHERE uid = 'c1'`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, nodes, gpu_allocated, start_time)
		VALUES ('p1', 'kubernetes', 'train-x7k2p-master-0', 'team-a', 'RUNNING', 'n1', 8, $1)`, hour0.Add(-time.Hour))
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'p1', 'w1'), ('kubernetes', 'p1', 'c1')`)
	exec(t, db, `INSERT INTO workload_instance_device (instance_id, node_name, device_id, address, start_at)
		SELECT 'p1', node_name, id, address, $1 FROM device WHERE node_name = 'n1'`, hour0.Add(-time.Hour))
}

// fakeVMServer answers every range query with values, or with no series while empty is set.
type fakeVMServer struct {
	mu      sync.Mutex
	empty   bool
	values  []float64
	queries []string
	ends    []string
}

func (f *fakeVMServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, r.Form.Get("query"))
	f.ends = append(f.ends, r.Form.Get("end"))
	w.Header().Set("Content-Type", "application/json")
	if f.empty || len(f.values) == 0 {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		return
	}
	var points []string
	for i, v := range f.values {
		points = append(points, fmt.Sprintf(`[%d,"%g"]`, hour0.Unix()+int64(i*60), v))
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"node":"n1"},"values":[%s]}]}}`,
		strings.Join(points, ","))
}

func newHourlyJob(t *testing.T, db *sql.DB, vm *fakeVMServer, now *time.Time) *hourlyJob {
	t.Helper()
	srv := httptest.NewServer(vm)
	t.Cleanup(srv.Close)
	return &hourlyJob{
		cfg: testConfig(), store: &store{db: db}, vm: vmclient.New(srv.URL),
		workspaces: func(context.Context) (map[string][]string, error) { return map[string][]string{"team-a": {"n1"}}, nil },
		metrics:    newMetrics(prometheus.NewRegistry()),
		now:        func() time.Time { return *now },
	}
}

type hourlyRow struct {
	total, allocated int
	avg              sql.NullFloat64
	gpuHours         float64
	noData           bool
}

func hourly(t *testing.T, db *sql.DB, dimension, value string, hour time.Time) (hourlyRow, bool) {
	t.Helper()
	var r hourlyRow
	err := db.QueryRow(`SELECT total_gpus, allocated_gpus, avg_utilization, total_gpu_hours, no_data FROM gpu_hourly_stats
		WHERE dimension_type = $1 AND dimension_value = $2 AND stat_hour = $3`, dimension, value, hour).
		Scan(&r.total, &r.allocated, &r.avg, &r.gpuHours, &r.noData)
	if err == sql.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func state(t *testing.T, db *sql.DB, key string) string {
	t.Helper()
	v, _, err := (&store{db: db}).state(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func setLastHourDone(t *testing.T, db *sql.DB, hour time.Time) {
	t.Helper()
	if err := (&store{db: db}).setState(context.Background(), lastHourDoneKey, hour.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

func TestAnHourWithoutSamplesIsWrittenCountedAndDone(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	now := hour0.Add(time.Hour + 5*time.Minute)
	vm := &fakeVMServer{empty: true}
	job := newHourlyJob(t, db, vm, &now)
	job.tick(context.Background())

	for _, d := range []struct{ dimension, value string }{
		{"cluster", "default"}, {"workspace", "team-a"}, {"namespace", "team-a"}, {"node", "n1"}, {"node", "n2"}, {"workload", "w1"},
	} {
		r, ok := hourly(t, db, d.dimension, d.value, hour0)
		if !ok || !r.noData || r.avg.Valid {
			t.Errorf("%s %s = %+v (found %v), want a no_data row without utilization", d.dimension, d.value, r, ok)
		}
	}
	if r, _ := hourly(t, db, "cluster", "default", hour0); r.total != 16 || r.allocated != 8 || r.gpuHours != 8 {
		t.Errorf("cluster = %+v, want 16 GPUs, 8 allocated and 8 GPU hours", r)
	}
	if _, ok := hourly(t, db, "node", "n3", hour0); ok {
		t.Error("a node whose GPUs are inactive has no row")
	}
	if got := state(t, db, lastHourDoneKey); got != hour0.Format(time.RFC3339) {
		t.Errorf("progress = %q, want the empty hour done", got)
	}
	for _, d := range Dimensions {
		if got := testutil.ToFloat64(job.metrics.emptyHours.WithLabelValues(d)); got != 1 {
			t.Errorf("empty hours of %s = %v, want 1", d, got)
		}
		if got := testutil.ToFloat64(job.metrics.noData.WithLabelValues(d)); got != 0 {
			t.Errorf("no data of %s after one empty hour = %v", d, got)
		}
	}
}

func TestThreeEmptyHoursInARowRaiseNoDataUntilSamplesReturn(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	exec(t, db, `INSERT INTO aggregation_state (key, value) VALUES ($1, $2)`, lastHourDoneKey, hour0.Add(-time.Hour).Format(time.RFC3339))
	now := hour0.Add(3*time.Hour + time.Minute)
	vm := &fakeVMServer{empty: true}
	job := newHourlyJob(t, db, vm, &now)
	job.tick(context.Background())

	if got := state(t, db, lastHourDoneKey); got != hour0.Add(2*time.Hour).Format(time.RFC3339) {
		t.Fatalf("progress = %q, want three hours done", got)
	}
	if got := testutil.ToFloat64(job.metrics.emptyStreak.WithLabelValues("cluster")); got != 3 {
		t.Errorf("streak = %v, want 3", got)
	}
	if got := testutil.ToFloat64(job.metrics.noData.WithLabelValues("cluster")); got != 1 {
		t.Errorf("no data = %v, want 1 after three empty hours", got)
	}
	if got := state(t, db, emptyStreakKey("cluster")); got != "3" {
		t.Errorf("stored streak = %q", got)
	}

	// Another replica takes over: it reads the streak, then samples return.
	vm.empty, vm.values = false, []float64{40, 60}
	now = now.Add(time.Hour)
	next := newHourlyJob(t, db, vm, &now)
	next.tick(context.Background())
	if got := testutil.ToFloat64(next.metrics.noData.WithLabelValues("cluster")); got != 0 {
		t.Errorf("no data = %v after an hour with samples", got)
	}
	r, ok := hourly(t, db, "cluster", "default", hour0.Add(3*time.Hour))
	if !ok || r.noData || !r.avg.Valid || r.avg.Float64 != 50 || r.gpuHours != 8 {
		t.Errorf("cluster = %+v", r)
	}
	if r, _ := hourly(t, db, "workload", "w1", hour0.Add(3*time.Hour)); r.allocated != 8 || r.gpuHours != 8 || r.avg.Float64 != 50 {
		t.Errorf("workload = %+v, want 8 GPUs for an hour", r)
	}
}

func TestAnHourIsTriedAgainWhenAQueryFails(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	now := hour0.Add(time.Hour + time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "vmselect unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	job := newHourlyJob(t, db, &fakeVMServer{}, &now)
	job.vm = vmclient.New(srv.URL)
	job.tick(context.Background())
	if got := state(t, db, lastHourDoneKey); got != "" {
		t.Errorf("progress = %q; a failed query is not an empty hour", got)
	}
	if got := testutil.ToFloat64(job.metrics.emptyHours.WithLabelValues("cluster")); got != 0 {
		t.Errorf("empty hours = %v", got)
	}
}

func TestStoreQueries(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	s := &store{db: db}
	ctx := context.Background()

	running, err := s.runningWorkloads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []workloadRef{{uid: "w1", name: "train-x7k2p", namespace: "team-a", safe: true, child: "c1"}}; !reflect.DeepEqual(running, want) {
		t.Errorf("running = %+v, want %+v", running, want)
	}
	// On a cluster SaFE does not push to, telemetry-gateway writes the SaFE Workload's row, safe-2, with
	// neither origin nor labels: the labels of its Pod tell it. notebook is not SaFE's.
	exec(t, db, `INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid) VALUES
		('safe-2', 'kubernetes', 'PyTorchJob', 'eval-1', 'team-a', NULL, 'safe-2'),
		('c2', 'kubernetes', 'PyTorchJob', 'eval-1', 'team-a', 'safe-2', 'safe-2'),
		('x3', 'kubernetes', 'Deployment', 'notebook', 'team-b', NULL, 'x3')`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, labels) VALUES
		('p2', 'kubernetes', 'eval-1-master-0', 'team-a', 'RUNNING', '{"primus-safe.workload.id": "eval-1", "primus-safe.workload.uid": "safe-2"}'),
		('p3', 'kubernetes', 'notebook-0', 'team-b', 'RUNNING', '{"app": "notebook"}')`)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES
		('kubernetes', 'p2', 'safe-2'), ('kubernetes', 'p2', 'c2'), ('kubernetes', 'p3', 'x3')`)
	if running, err = s.runningWorkloads(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []workloadRef{
		{uid: "safe-2", name: "eval-1", namespace: "team-a", safe: true, child: "c2"},
		{uid: "w1", name: "train-x7k2p", namespace: "team-a", safe: true, child: "c1"},
		{uid: "x3", name: "notebook", namespace: "team-b"},
	}; !reflect.DeepEqual(running, want) {
		t.Errorf("running = %+v, want %+v", running, want)
	}
	capacity, err := s.gpuCapacityByNode(ctx)
	if err != nil || !reflect.DeepEqual(capacity, map[string]int{"n1": 8, "n2": 8}) {
		t.Errorf("capacity = %v, %v", capacity, err)
	}
	if got, err := s.allocatedGPUByNode(ctx, time.Time{}, time.Time{}); err != nil || got["n1"] != 8 {
		t.Errorf("allocated now = %v, %v", got, err)
	}
	if got, _ := s.allocatedGPUByNode(ctx, hour0.Add(-3*time.Hour), hour0.Add(-2*time.Hour)); len(got) != 0 {
		t.Errorf("allocated before the binding = %v", got)
	}

	end := hour0.Add(30 * time.Minute)
	exec(t, db, `UPDATE workload_instances SET state = 'COMPLETED', end_time = $1`, end)
	if running, _ := s.runningWorkloads(ctx); len(running) != 0 {
		t.Errorf("running after the end = %+v", running)
	}
	ends, err := s.workloadEnds(ctx, []string{"w1", "unknown"})
	if err != nil || len(ends) != 1 || !ends["w1"].Equal(end) {
		t.Errorf("ends = %v, %v", ends, err)
	}
}

func TestWorkloadStatisticKeepsCurrentAndRunAverageApart(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	s := &store{db: db}
	ctx := context.Background()
	if err := s.upsertCurrentUtilization(ctx, map[string]float64{"w1": 37.5}); err != nil {
		t.Fatal(err)
	}
	read := func() (avg, current sql.NullFloat64, end sql.NullTime) {
		t.Helper()
		if err := db.QueryRow(`SELECT avg_utilization, current_utilization, stat_end FROM workload_statistic WHERE workload_id = 'w1'`).
			Scan(&avg, &current, &end); err != nil {
			t.Fatal(err)
		}
		return
	}
	if avg, current, end := read(); avg.Valid || current.Float64 != 37.5 || end.Valid {
		t.Errorf("while running: avg %v, current %v, end %v", avg, current, end)
	}

	vm := &fakeVMServer{values: []float64{20, 40}}
	srv := httptest.NewServer(vm)
	t.Cleanup(srv.Close)
	job := &workloadStatsJob{cfg: testConfig(), store: s, vm: vmclient.New(srv.URL), metrics: newMetrics(prometheus.NewRegistry())}
	job.scan(ctx)
	if avg, _, _ := read(); avg.Valid {
		t.Fatal("a running workload got the statistics of its run")
	}

	exec(t, db, `UPDATE workload_instances SET state = 'COMPLETED', end_time = $1`, hour0)
	job.scan(ctx)
	if avg, _, _ := read(); avg.Valid {
		t.Fatal("an ended workload got the statistics of its run before the hourly job did its last hour")
	}
	setLastHourDone(t, db, hour0.Add(-time.Hour))
	job.scan(ctx)
	avg, current, end := read()
	if !avg.Valid || avg.Float64 != 30 || current.Valid || !end.Valid {
		t.Errorf("after the end: avg %v, current %v, end %v; want 30, cleared, set", avg, current, end)
	}
	var gpuHours float64
	_ = db.QueryRow(`SELECT gpu_hours FROM workload_statistic WHERE workload_id = 'w1'`).Scan(&gpuHours)
	if gpuHours != 8 {
		t.Errorf("gpu hours = %v, want 8 GPUs for an hour", gpuHours)
	}

	// A run without a sample is done once, without a utilization.
	exec(t, db, `INSERT INTO workload (uid, infra_type, name, namespace, root_uid) VALUES ('w2', 'kubernetes', 'quiet', 'team-a', 'w2')`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, state, gpu_allocated, start_time, end_time)
		VALUES ('p2', 'kubernetes', 'quiet-0', 'FAILED', 1, $1, $2)`, hour0, hour0.Add(time.Minute))
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'p2', 'w2')`)
	vm.empty = true
	setLastHourDone(t, db, hour0)
	job.scan(ctx)
	var quietAvg sql.NullFloat64
	var quietEnd sql.NullTime
	if err := db.QueryRow(`SELECT avg_utilization, stat_end FROM workload_statistic WHERE workload_id = 'w2'`).Scan(&quietAvg, &quietEnd); err != nil {
		t.Fatal(err)
	}
	if quietAvg.Valid || !quietEnd.Valid {
		t.Errorf("quiet run: avg %v, end %v", quietAvg, quietEnd)
	}
}

func TestNodeStatisticKeepsTheLatest(t *testing.T) {
	db := dbtest.Open(t)
	s := &store{db: db}
	ctx := context.Background()
	if err := s.upsertNodeStatistics(ctx, []nodeStatistic{{node: "n1", total: 8, allocated: 4, avg3h: ptr(12.5)}}); err != nil {
		t.Fatal(err)
	}
	if err := s.upsertNodeStatistics(ctx, []nodeStatistic{{node: "n1", total: 8, allocated: 8, avg3h: ptr(40), current: ptr(55)}}); err != nil {
		t.Fatal(err)
	}
	var n, alloc int
	var avg, current sql.NullFloat64
	if err := db.QueryRow(`SELECT COUNT(*) OVER (), allocated_gpus, avg_utilization_3h, current_utilization FROM node_statistic`).
		Scan(&n, &alloc, &avg, &current); err != nil {
		t.Fatal(err)
	}
	if n != 1 || alloc != 8 || avg.Float64 != 40 || current.Float64 != 55 {
		t.Errorf("node_statistic = %d rows, allocated %d, avg %v, current %v", n, alloc, avg, current)
	}
}

func TestOverviewCountsGPUNodesAndReadyOnes(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}}},
	}
	exec(t, db, `INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization) VALUES ('cluster', 'default', $1, 42)`, hour0)
	exec(t, db, `INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization, no_data) VALUES ('cluster', 'default', $1, NULL, TRUE)`, hour0.Add(time.Hour))
	job := &overviewJob{cfg: testConfig(), store: &store{db: db}, metrics: newMetrics(prometheus.NewRegistry()),
		nodes: func(context.Context) ([]corev1.Node, error) { return nodes, nil }}
	if err := job.computeOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var total, healthy, faulted, gpus, alloc, running int
	var avg float64
	if err := db.QueryRow(`SELECT total_nodes, healthy_nodes, faulted_nodes, total_gpus, allocated_gpus, running_workloads, avg_utilization
		FROM cluster_overview_cache WHERE id = 1`).Scan(&total, &healthy, &faulted, &gpus, &alloc, &running, &avg); err != nil {
		t.Fatal(err)
	}
	if total != 2 || healthy != 1 || faulted != 1 || gpus != 16 || alloc != 8 || running != 1 || avg != 42 {
		t.Errorf("overview = nodes %d/%d/%d gpus %d/%d workloads %d avg %v", total, healthy, faulted, gpus, alloc, running, avg)
	}
}

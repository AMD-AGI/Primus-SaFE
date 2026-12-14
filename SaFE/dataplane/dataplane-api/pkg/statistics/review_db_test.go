/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"database/sql"
	"math"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/dbtest"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// instance adds a Kubernetes instance of the top workload uid, creating the workload in namespace
// when it does not exist.
func instance(t *testing.T, db *sql.DB, uid, namespace, id, state string, gpus int, start time.Time, end *time.Time) {
	t.Helper()
	exec(t, db, `INSERT INTO workload (uid, infra_type, name, namespace, root_uid) VALUES ($1, 'kubernetes', $1, $2, $1)
		ON CONFLICT DO NOTHING`, uid, namespace)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, gpu_allocated, start_time, end_time)
		VALUES ($1, 'kubernetes', $1, $2, $3, $4, $5, $6)`, id, namespace, state, gpus, start, end)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', $1, $2)`, id, uid)
}

func ends(d time.Duration) *time.Time {
	v := hour0.Add(d)
	return &v
}

func newWorkloadStatsJob(t *testing.T, db *sql.DB, vm *fakeVMServer) *workloadStatsJob {
	t.Helper()
	srv := httptest.NewServer(vm)
	t.Cleanup(srv.Close)
	return &workloadStatsJob{cfg: testConfig(), store: &store{db: db}, vm: vmclient.New(srv.URL), metrics: newMetrics(prometheus.NewRegistry())}
}

type runStatistic struct {
	avg      sql.NullFloat64
	gpuHours float64
	end      sql.NullTime
}

func runStatisticOf(t *testing.T, db *sql.DB, uid string) (runStatistic, bool) {
	t.Helper()
	var r runStatistic
	err := db.QueryRow(`SELECT avg_utilization, COALESCE(gpu_hours, 0), stat_end FROM workload_statistic WHERE workload_id = $1`, uid).
		Scan(&r.avg, &r.gpuHours, &r.end)
	if err == sql.ErrNoRows {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func TestAWorkloadWithAnInstanceStillRunningIsNotFinalized(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	// w1's p1 runs on; a replaced worker of w1 has ended.
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, gpu_allocated, start_time, end_time)
		VALUES ('p3', 'kubernetes', 'train-x7k2p-worker-0', 'team-a', 'FAILED', 8, $1, $2)`, hour0.Add(-time.Hour), hour0)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'p3', 'w1')`)
	setLastHourDone(t, db, hour0.Add(5*time.Hour))
	newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}}).scan(context.Background())
	if r, ok := runStatisticOf(t, db, "w1"); ok && r.end.Valid {
		t.Errorf("w1 is still running but its run was finalized: %+v", r)
	}
}

func TestARetryNotYetStartedHoldsTheWorkloadBack(t *testing.T) {
	db := dbtest.Open(t)
	instance(t, db, "w10", "team-b", "t1", "FAILED", 4, hour0.Add(-time.Hour), ends(-30*time.Minute))
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, gpu_allocated)
		VALUES ('t2', 'kubernetes', 't2', 'team-b', 'PENDING', 4)`)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 't2', 'w10')`)
	// A workload whose only instance was cancelled before it started has no run.
	exec(t, db, `INSERT INTO workload (uid, infra_type, name, namespace, root_uid) VALUES ('w11', 'kubernetes', 'w11', 'team-b', 'w11')`)
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, gpu_allocated)
		VALUES ('t3', 'kubernetes', 't3', 'team-b', 'CANCELLED', 4)`)
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 't3', 'w11')`)
	setLastHourDone(t, db, hour0)
	job := newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}})
	ctx := context.Background()

	job.scan(ctx)
	if _, ok := runStatisticOf(t, db, "w10"); ok {
		t.Fatal("finalized while its retry is pending")
	}
	if _, ok := runStatisticOf(t, db, "w11"); ok {
		t.Error("a workload that never started got the statistics of a run")
	}

	// The retry is cancelled before it starts: the workload ended with its first pod.
	exec(t, db, `UPDATE workload_instances SET state = 'CANCELLED' WHERE instance_id = 't2'`)
	job.scan(ctx)
	if r, ok := runStatisticOf(t, db, "w10"); !ok || !r.end.Valid || r.gpuHours != 2 {
		t.Errorf("w10 = %+v (found %v), want finalized with 4 GPUs for half an hour", r, ok)
	}
}

func TestAWorkloadThatRunsAgainIsDoneAgain(t *testing.T) {
	db := dbtest.Open(t)
	instance(t, db, "w14", "team-b", "a1", "FAILED", 4, hour0.Add(-time.Hour), ends(-30*time.Minute))
	setLastHourDone(t, db, hour0)
	job := newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}})
	ctx := context.Background()
	job.scan(ctx)
	if r, ok := runStatisticOf(t, db, "w14"); !ok || r.gpuHours != 2 {
		t.Fatalf("first run = %+v (found %v), want 2 GPU hours", r, ok)
	}

	// Rescheduled under the same uid after the first run was done: it runs an hour and completes.
	instance(t, db, "w14", "team-b", "a2", "RUNNING", 4, hour0.Add(2*time.Hour), nil)
	if err := (&store{db: db}).upsertCurrentUtilization(ctx, map[string]float64{"w14": 70}); err != nil {
		t.Fatal(err)
	}
	job.scan(ctx)
	if r, _ := runStatisticOf(t, db, "w14"); r.gpuHours != 2 {
		t.Errorf("redone while the second run runs: %+v", r)
	}
	exec(t, db, `UPDATE workload_instances SET state = 'COMPLETED', end_time = $1 WHERE instance_id = 'a2'`, hour0.Add(3*time.Hour))
	setLastHourDone(t, db, hour0.Add(3*time.Hour))
	job.scan(ctx)
	r, _ := runStatisticOf(t, db, "w14")
	if r.gpuHours != 6 || !r.end.Valid || !r.end.Time.Equal(hour0.Add(3*time.Hour)) {
		t.Errorf("after the second run = %+v, want 6 GPU hours to the second run's end", r)
	}
	var current sql.NullFloat64
	if err := db.QueryRow(`SELECT current_utilization FROM workload_statistic WHERE workload_id = 'w14'`).Scan(&current); err != nil || current.Valid {
		t.Errorf("current utilization = %v, %v; want cleared once the workload ended again", current, err)
	}
}

func TestAnInstanceThatNeverStartedDoesNotEndTheRun(t *testing.T) {
	db := dbtest.Open(t)
	instance(t, db, "w15", "team-b", "b1", "FAILED", 4, hour0.Add(-time.Hour), ends(-30*time.Minute))
	// A retry deleted while pending, closed by telemetry-gateway with an end and no start.
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, namespace, state, gpu_allocated, end_time)
		VALUES ('b2', 'kubernetes', 'b2', 'team-b', 'COMPLETED', 4, $1)`, hour0.Add(30*time.Hour))
	exec(t, db, `INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid) VALUES ('kubernetes', 'b2', 'w15')`)
	setLastHourDone(t, db, hour0)
	newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}}).scan(context.Background())
	if r, ok := runStatisticOf(t, db, "w15"); !ok || !r.end.Valid || !r.end.Time.Equal(hour0.Add(-30*time.Minute)) {
		t.Errorf("w15 = %+v (found %v), want the run to end with b1", r, ok)
	}
}

func TestSlurmJobsOneAfterAnotherOnANodeAreNotAddedUp(t *testing.T) {
	db := dbtest.Open(t)
	job := func(id string, gpus int, from, to time.Duration) {
		exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, state, nodes, gpu_allocated, start_time, end_time)
			VALUES ($1, 'spur', $1, 'COMPLETED', 'n9', $2, $3, $4)`, id, gpus, hour0.Add(from), hour0.Add(to))
	}
	job("a", 4, 0, 20*time.Minute)
	job("b", 4, 30*time.Minute, 50*time.Minute)
	got, err := (&store{db: db}).allocatedGPUByNode(context.Background(), hour0, hour0.Add(time.Hour))
	if err != nil || got["n9"] != 4 {
		t.Errorf("allocated = %v, %v; want 4 on n9 for two 4-GPU jobs one after another", got, err)
	}
	job("c", 2, 10*time.Minute, 40*time.Minute)
	if got, _ := (&store{db: db}).allocatedGPUByNode(context.Background(), hour0, hour0.Add(time.Hour)); got["n9"] != 6 {
		t.Errorf("allocated = %v; want 6 on n9 with a 2-GPU job overlapping each", got)
	}
}

func TestTheRunAverageWaitsForTheLastHourAndWeighsIt(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	exec(t, db, `UPDATE workload_instances SET state = 'COMPLETED', end_time = $1`, hour0.Add(30*time.Minute))
	exec(t, db, `INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization) VALUES
		('workload', 'w1', $1, 10)`, hour0.Add(-time.Hour))
	job := newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}})
	ctx := context.Background()

	job.scan(ctx)
	if _, ok := runStatisticOf(t, db, "w1"); ok {
		t.Fatal("finalized before the hourly job ran at all")
	}
	setLastHourDone(t, db, hour0.Add(-time.Hour))
	job.scan(ctx)
	if _, ok := runStatisticOf(t, db, "w1"); ok {
		t.Fatal("finalized before the hourly job did the hour the run ended in")
	}

	exec(t, db, `INSERT INTO gpu_hourly_stats (dimension_type, dimension_value, stat_hour, avg_utilization) VALUES
		('workload', 'w1', $1, 90)`, hour0)
	setLastHourDone(t, db, hour0)
	job.scan(ctx)
	r, ok := runStatisticOf(t, db, "w1")
	if want := (10*60 + 90*30) / 90.0; !ok || !r.avg.Valid || math.Abs(r.avg.Float64-want) > 1e-3 {
		t.Errorf("run average = %+v, want %.2f: the full hour and the half hour weighed by their part of the run", r, want)
	}
	if r.gpuHours != 12 {
		t.Errorf("gpu hours = %v, want 8 GPUs for 1.5 hours", r.gpuHours)
	}
}

func TestGPUHoursCountEachInstanceOverItsOwnRun(t *testing.T) {
	db := dbtest.Open(t)
	// A pod replaced half way: 8 GPUs for an hour, not 16.
	instance(t, db, "w4", "team-b", "q1", "FAILED", 8, hour0.Add(-time.Hour), ends(-30*time.Minute))
	instance(t, db, "w4", "team-b", "q2", "COMPLETED", 8, hour0.Add(-30*time.Minute), ends(0))
	// A requeued Slurm job: the earlier run's GPUs are the later run's.
	instance(t, db, "w3", "team-b", "j1", "SUPERSEDED", 0, hour0.Add(-2*time.Hour), ends(-time.Hour))
	instance(t, db, "w3", "team-b", "j2", "COMPLETED", 4, hour0.Add(-time.Hour), ends(0))
	setLastHourDone(t, db, hour0)
	newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}}).scan(context.Background())
	for uid, want := range map[string]float64{"w4": 8, "w3": 8} {
		if r, ok := runStatisticOf(t, db, uid); !ok || math.Abs(r.gpuHours-want) > 1e-9 {
			t.Errorf("%s: %+v (found %v), want %v GPU hours", uid, r, ok, want)
		}
	}
}

func TestTheHourlyDimensionsCountGPUsHeldAtOnce(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	// A pod and its replacement in the same hour.
	instance(t, db, "w5", "team-b", "r1", "FAILED", 8, hour0, ends(20*time.Minute))
	instance(t, db, "w5", "team-b", "r2", "COMPLETED", 8, hour0.Add(20*time.Minute), ends(time.Hour))
	// A workload cancelled in the hour.
	instance(t, db, "w6", "team-c", "c6", "CANCELLED", 2, hour0, ends(30*time.Minute))
	// Namespaces whose last workload ended long ago and recently.
	instance(t, db, "w7", "old-ns", "o7", "COMPLETED", 1, hour0.Add(-9*24*time.Hour), ends(-8*24*time.Hour))
	instance(t, db, "w8", "recent-ns", "o8", "COMPLETED", 1, hour0.Add(-2*24*time.Hour), ends(-24*time.Hour))
	// A namespace whose first workload started after the hour.
	instance(t, db, "w9", "later-ns", "o9", "RUNNING", 1, hour0.Add(2*time.Hour), nil)
	// A started instance still PENDING counts for neither its workload nor its namespace.
	instance(t, db, "w12", "team-d", "o12", "PENDING", 2, hour0.Add(10*time.Minute), nil)
	// A pod on a lost node, in a state telemetry-gateway does not name, counts.
	instance(t, db, "w13", "team-e", "o13", "Unknown", 2, hour0.Add(10*time.Minute), nil)
	// A Slurm job on n1 and n2, which has no device bindings.
	exec(t, db, `INSERT INTO workload_instances (instance_id, infra_type, name, state, nodes, gpu_allocated, start_time)
		VALUES ('s1', 'slurm', 'sbatch', 'RUNNING', 'n[1-2]', 8, $1)`, hour0.Add(-time.Hour))

	now := hour0.Add(time.Hour + 5*time.Minute)
	vm := &fakeVMServer{values: []float64{40, 60}}
	job := newHourlyJob(t, db, vm, &now)
	job.tick(context.Background())
	if got := state(t, db, lastHourDoneKey); got != hour0.Format(time.RFC3339) {
		t.Fatalf("progress = %q", got)
	}

	if r, _ := hourly(t, db, "workload", "w5", hour0); r.allocated != 8 || r.gpuHours != 8 {
		t.Errorf("w5 = %+v, want 8 GPUs and 8 GPU hours: the replacement does not add up", r)
	}
	if r, ok := hourly(t, db, "workload", "w6", hour0); !ok || r.allocated != 2 || r.gpuHours != 1 {
		t.Errorf("w6 = %+v (found %v), want the cancelled workload's 2 GPUs for half an hour", r, ok)
	}
	if r, _ := hourly(t, db, "namespace", "team-b", hour0); r.allocated != 8 || r.gpuHours != 8 {
		t.Errorf("namespace team-b = %+v, want 8 GPUs and 8 GPU hours", r)
	}
	if _, ok := hourly(t, db, "namespace", "old-ns", hour0); ok {
		t.Error("a namespace idle for 8 days still gets rows")
	}
	if _, ok := hourly(t, db, "namespace", "recent-ns", hour0); !ok {
		t.Error("a namespace idle for a day has no row")
	}
	if _, ok := hourly(t, db, "namespace", "later-ns", hour0); ok {
		t.Error("a namespace gets a row for an hour before its first workload")
	}
	if r, _ := hourly(t, db, "namespace", "team-d", hour0); r.allocated != 0 {
		t.Errorf("namespace team-d = %+v, want no GPUs for a PENDING instance", r)
	}
	if _, ok := hourly(t, db, "workload", "w12", hour0); ok {
		t.Error("a PENDING instance's workload got a row")
	}
	if r, ok := hourly(t, db, "workload", "w13", hour0); !ok || r.allocated != 2 {
		t.Errorf("w13 = %+v (found %v), want the 2 GPUs of its Unknown pod", r, ok)
	}
	if r, _ := hourly(t, db, "node", "n2", hour0); r.allocated != 4 {
		t.Errorf("n2 = %+v, want half of the Slurm job's 8 GPUs", r)
	}
	if r, _ := hourly(t, db, "node", "n1", hour0); r.allocated != 8 {
		t.Errorf("n1 = %+v, want its 8 GPUs, capped", r)
	}
	if r, _ := hourly(t, db, "cluster", "default", hour0); r.allocated != 12 {
		t.Errorf("cluster = %+v, want 12 allocated", r)
	}

	want := strconv.FormatInt(hour0.Add(time.Hour-testConfig().Step).Unix(), 10)
	for i, end := range vm.ends {
		if end != want {
			t.Errorf("query %d (%s) ends at %s, want %s: the next hour's first sample is not this hour's", i, vm.queries[i], end, want)
		}
	}

	now2, err := (&store{db: db}).allocatedGPUByNode(context.Background(), time.Time{}, time.Time{})
	if err != nil || now2["n2"] != 4 || now2["n1"] != 12 {
		t.Errorf("allocated now = %v, %v; want n2 4 and n1 8 bound plus 4 (capped by callers)", now2, err)
	}
}

func TestTheRunWaitsForTheFirstHour(t *testing.T) {
	db := dbtest.Open(t)
	seed(t, db)
	exec(t, db, `UPDATE workload_instances SET state = 'COMPLETED', end_time = $1`, hour0)
	setLastHourDone(t, db, hour0)
	exec(t, db, `UPDATE aggregation_state SET value = 'not a time' WHERE key = $1`, lastHourDoneKey)
	newWorkloadStatsJob(t, db, &fakeVMServer{values: []float64{50}}).scan(context.Background())
	if _, ok := runStatisticOf(t, db, "w1"); ok {
		t.Error("finalized without a readable hourly progress")
	}
}

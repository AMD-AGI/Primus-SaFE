/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// runEvery runs fn now and then every interval until ctx ends.
func runEvery(ctx context.Context, interval time.Duration, fn func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	fn(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

// --- the utilization cache: gpu_util_cache ---

// cacheWindow is one level of the four-level utilization cache.
type cacheWindow struct {
	name     string
	interval time.Duration
	// span is the range averaged over; zero is the instant value.
	span time.Duration
}

var cacheWindows = []cacheWindow{
	{name: "realtime", interval: time.Minute},
	{name: "1h", interval: 5 * time.Minute, span: time.Hour},
	{name: "6h", interval: 15 * time.Minute, span: 6 * time.Hour},
	{name: "24h", interval: 30 * time.Minute, span: 24 * time.Hour},
}

// cacheJob refreshes each running workload's utilization at four levels, each on its own ticker.
type cacheJob struct {
	cfg     Config
	store   *store
	vm      *vmclient.Client
	metrics *metrics
}

func (j *cacheJob) run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, w := range cacheWindows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runEvery(ctx, w.interval, func(ctx context.Context) { j.refresh(ctx, w) })
		}()
	}
	wg.Wait()
}

// query averages all of a workload's GPUs; Robust's averaged each GPU over the span and kept
// whichever series came first.
func (j *cacheJob) query(w cacheWindow, uid string) string {
	sel := fmt.Sprintf(`%s{%s=%s}`, j.cfg.Metrics.WorkloadGPUUtilization, j.cfg.Metrics.WorkloadUIDLabel, strconv.Quote(uid))
	if w.span == 0 {
		return fmt.Sprintf(`avg(%s)`, sel)
	}
	return fmt.Sprintf(`avg(avg_over_time(%s[%s]))`, sel, promDuration(w.span))
}

func (j *cacheJob) refresh(ctx context.Context, w cacheWindow) {
	workloads, err := j.store.runningWorkloads(ctx)
	if err != nil {
		j.metrics.jobErrors.WithLabelValues(jobCache).Inc()
		klog.Errorf("[statistics/cache] list workloads: %v", err)
		return
	}
	updated := 0
	for _, wl := range workloads {
		val, err := j.vm.InstantQuery(ctx, j.query(w, wl.uid), time.Time{})
		if err != nil {
			klog.V(3).Infof("[statistics/cache] %s of %s: %v", w.name, wl.uid, err)
			continue
		}
		if _, err := j.store.db.ExecContext(ctx, `
			INSERT INTO gpu_util_cache (workload_id, "window", utilization, updated_at)
			VALUES ($1, $2, $3, NOW())
			ON CONFLICT (workload_id, "window") DO UPDATE SET utilization = EXCLUDED.utilization, updated_at = NOW()`,
			wl.uid, w.name, val); err != nil {
			j.metrics.jobErrors.WithLabelValues(jobCache).Inc()
			klog.Warningf("[statistics/cache] upsert %s of %s: %v", w.name, wl.uid, err)
			continue
		}
		updated++
	}
	j.metrics.lastSuccess.WithLabelValues(jobCache).SetToCurrentTime()
	klog.V(2).Infof("[statistics/cache] %s: refreshed %d of %d workloads", w.name, updated, len(workloads))
}

func promDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%ds", d/time.Second)
}

// --- statistics of ended workloads: workload_statistic ---

// workloadStatsJob writes the statistics of the run of each ended workload, once, into
// avg_utilization and the percentiles. A running workload's row only holds current_utilization,
// written by the objects round, so a row whose stat_end is unset is still to be done.
type workloadStatsJob struct {
	cfg     Config
	store   *store
	vm      *vmclient.Client
	metrics *metrics
}

func (j *workloadStatsJob) run(ctx context.Context) {
	runEvery(ctx, j.cfg.Interval, j.scan)
}

// scan does at most 20 ended workloads a run, once the hourly job has done the hour each ended in,
// so their hourly rows cover the whole run. A workload has ended when one of its instances started,
// every instance has a final state, and every one that started has an end: a retry not yet
// started, which telemetry-gateway writes without a start, holds it back. The run ends with the
// last instance that started; one deleted while pending has an end but no run. A workload already
// done is done again, over all its instances, when an instance that started ended after it: SaFE
// reschedules a Workload after a failover or a preemption under the same uid, possibly hours later.
// A SUPERSEDED instance is an earlier run of a Slurm job: it is closed, so it does not hold the
// workload back, and it widens the window to the job's first start, but its GPUs are those of the
// run that replaced it. GPU hours are each instance's GPUs times its own run, so an instance and its
// replacement are not counted over each other's time.
func (j *workloadStatsJob) scan(ctx context.Context) {
	done, ok, err := j.store.state(ctx, lastHourDoneKey)
	if err != nil {
		j.metrics.jobErrors.WithLabelValues(jobWorkloadStats).Inc()
		klog.Errorf("[statistics/workloads] read the hourly progress: %v", err)
		return
	}
	lastHour, perr := time.Parse(time.RFC3339, done)
	if !ok || perr != nil {
		klog.V(2).Infof("[statistics/workloads] waiting for the first hour of the hourly statistics")
		return
	}
	rows, err := j.store.db.QueryContext(ctx, `
		SELECT w.uid, MIN(wi.start_time), MAX(wi.end_time) FILTER (WHERE wi.start_time IS NOT NULL),
		       (COALESCE(SUM(wi.gpu_allocated * EXTRACT(EPOCH FROM wi.end_time - wi.start_time))
		                     FILTER (WHERE wi.state <> 'SUPERSEDED'), 0)
		        + COALESCE(MAX(wi.gpu_allocated) FILTER (WHERE wi.state <> 'SUPERSEDED'), 0)
		          * COALESCE(SUM(EXTRACT(EPOCH FROM wi.end_time - wi.start_time))
		                     FILTER (WHERE wi.state = 'SUPERSEDED'), 0)) / 3600.0
		FROM workload w
		JOIN workload_instance_reference r ON r.workload_uid = w.uid
		JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		LEFT JOIN workload_statistic s ON s.workload_id = w.uid
		WHERE `+rootFilter+`
		  AND (s.workload_id IS NULL OR s.stat_end IS NULL OR EXISTS (
		        SELECT 1 FROM workload_instance_reference r2
		        JOIN workload_instances wi2 ON wi2.infra_type = r2.infra_type AND wi2.instance_id = r2.instance_id
		        WHERE r2.workload_uid = w.uid AND wi2.start_time IS NOT NULL AND wi2.end_time > s.stat_end))
		GROUP BY w.uid
		HAVING BOOL_AND(wi.state IN ('COMPLETED', 'FAILED', 'TIMEOUT', 'CANCELLED', 'SUPERSEDED')
		                AND (wi.end_time IS NOT NULL OR wi.start_time IS NULL))
		   AND BOOL_OR(wi.state <> 'SUPERSEDED')
		   AND MIN(wi.start_time) IS NOT NULL
		   AND MAX(wi.end_time) FILTER (WHERE wi.start_time IS NOT NULL) <= $1
		LIMIT 20`, lastHour.Add(time.Hour))
	if err != nil {
		j.metrics.jobErrors.WithLabelValues(jobWorkloadStats).Inc()
		klog.Errorf("[statistics/workloads] list ended workloads: %v", err)
		return
	}
	type pending struct {
		uid        string
		start, end time.Time
		gpuHours   float64
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.uid, &p.start, &p.end, &p.gpuHours); err != nil {
			continue
		}
		todo = append(todo, p)
	}
	rows.Close()
	failed := false
	for _, p := range todo {
		if err := j.computeAndStore(ctx, p.uid, p.start, p.end, p.gpuHours); err != nil {
			failed = true
			klog.V(2).Infof("[statistics/workloads] %s: %v", p.uid, err)
		}
	}
	if failed {
		j.metrics.jobErrors.WithLabelValues(jobWorkloadStats).Inc()
		return
	}
	j.metrics.lastSuccess.WithLabelValues(jobWorkloadStats).SetToCurrentTime()
}

// computeAndStore reads the workload's hourly rows, or VictoriaMetrics for its last 24 hours
// without them. The average weighs each hour by the part of the run it covers, so a partial first or
// last hour counts for that part; the percentiles are those of the hourly averages. A run without a
// sample is written with stat_end and no utilization, so it is not tried again.
// current_utilization is cleared: the workload is no longer running.
func (j *workloadStatsJob) computeAndStore(ctx context.Context, uid string, start, end time.Time, gpuHours float64) error {
	hours, err := j.hourlyValues(ctx, uid)
	if err != nil {
		return err
	}
	stats := weightedStats(hours, start, end)
	if stats == nil {
		vals, err := j.vmValues(ctx, uid, start, end)
		if err != nil {
			return err
		}
		stats = statsOf(vals)
	}
	var avg, p50, p90, p95 any
	if stats != nil {
		avg, p50, p90, p95 = stats.avg, stats.p50, stats.p90, stats.p95
	}
	_, err = j.store.db.ExecContext(ctx, `
		INSERT INTO workload_statistic
			(workload_id, avg_utilization, p50_utilization, p90_utilization, p95_utilization,
			 gpu_hours, stat_start, stat_end, current_utilization, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, NOW())
		ON CONFLICT (workload_id) DO UPDATE SET
			avg_utilization = EXCLUDED.avg_utilization,
			p50_utilization = EXCLUDED.p50_utilization,
			p90_utilization = EXCLUDED.p90_utilization,
			p95_utilization = EXCLUDED.p95_utilization,
			gpu_hours = EXCLUDED.gpu_hours,
			stat_start = EXCLUDED.stat_start,
			stat_end = EXCLUDED.stat_end,
			current_utilization = NULL,
			updated_at = NOW()`,
		uid, avg, p50, p90, p95, gpuHours, start, end)
	return err
}

// hourValue is the average of one hourly row.
type hourValue struct {
	hour time.Time
	avg  float64
}

func (j *workloadStatsJob) hourlyValues(ctx context.Context, uid string) ([]hourValue, error) {
	rows, err := j.store.db.QueryContext(ctx, `
		SELECT stat_hour, avg_utilization FROM gpu_hourly_stats
		WHERE dimension_type = 'workload' AND dimension_value = $1 AND NOT no_data AND avg_utilization IS NOT NULL
		ORDER BY stat_hour`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vals []hourValue
	for rows.Next() {
		var v hourValue
		if err := rows.Scan(&v.hour, &v.avg); err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	return vals, rows.Err()
}

// weightedStats is the statistics of the hours that overlap [start, end], the average weighted by
// the overlap; nil when none does.
func weightedStats(hours []hourValue, start, end time.Time) *hourStats {
	var vals []float64
	var sum, weight float64
	for _, h := range hours {
		from, to := maxTime(h.hour, start), minTime(h.hour.Add(time.Hour), end)
		if !to.After(from) {
			continue
		}
		w := to.Sub(from).Seconds()
		sum += h.avg * w
		weight += w
		vals = append(vals, h.avg)
	}
	stats := statsOf(vals)
	if stats != nil {
		stats.avg = sum / weight
	}
	return stats
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (j *workloadStatsJob) vmValues(ctx context.Context, uid string, start, end time.Time) ([]float64, error) {
	if end.Sub(start) > 24*time.Hour {
		start = end.Add(-24 * time.Hour)
	}
	query := fmt.Sprintf(`avg(%s{%s=%s})`, j.cfg.Metrics.WorkloadGPUUtilization, j.cfg.Metrics.WorkloadUIDLabel, strconv.Quote(uid))
	points, err := j.vm.RangeQuery(ctx, query, start, end, int(j.cfg.Step/time.Second))
	if err != nil {
		return nil, err
	}
	return extractValues(points), nil
}

// --- the cluster overview: cluster_overview_cache ---

// overviewJob keeps the one row of cluster_overview_cache. Nodes are the nodes with GPUs, healthy
// when their Node is Ready; Robust read both from its nodes table, which nothing writes here.
type overviewJob struct {
	cfg     Config
	store   *store
	nodes   func(ctx context.Context) ([]corev1.Node, error)
	metrics *metrics
}

func (j *overviewJob) run(ctx context.Context) {
	runEvery(ctx, j.cfg.Interval, j.compute)
}

func (j *overviewJob) compute(ctx context.Context) {
	if err := j.computeOnce(ctx); err != nil {
		j.metrics.jobErrors.WithLabelValues(jobOverview).Inc()
		klog.Errorf("[statistics/overview] %v", err)
		return
	}
	j.metrics.lastSuccess.WithLabelValues(jobOverview).SetToCurrentTime()
}

func (j *overviewJob) computeOnce(ctx context.Context) error {
	capacity, err := j.store.gpuCapacityByNode(ctx)
	if err != nil {
		return fmt.Errorf("gpu capacity: %w", err)
	}
	allocated, err := j.store.allocatedGPUByNode(ctx, time.Time{}, time.Time{})
	if err != nil {
		return fmt.Errorf("allocated gpus: %w", err)
	}
	nodes, err := j.nodes(ctx)
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	ready := map[string]bool{}
	for i := range nodes {
		ready[nodes[i].Name] = nodeReady(&nodes[i])
	}
	totalNodes, healthy, totalGPUs, allocGPUs := 0, 0, 0, 0
	for node, n := range capacity {
		if n <= 0 {
			continue
		}
		totalNodes++
		if ready[node] {
			healthy++
		}
		totalGPUs += n
		allocGPUs += min(allocated[node], n)
	}

	var running int
	if err := j.store.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT w.uid)
		FROM workload w
		JOIN workload_instance_reference ref ON ref.workload_uid = w.uid
		JOIN workload_instances wi ON wi.infra_type = ref.infra_type AND wi.instance_id = ref.instance_id
		WHERE `+rootFilter+`
		  AND ((wi.infra_type = 'kubernetes' AND COALESCE(wi.nodes, '') <> ''
		        AND wi.state NOT IN ('COMPLETED','FAILED','CANCELLED','TIMEOUT'))
		       OR (wi.infra_type IN ('slurm','spur') AND wi.state = 'RUNNING'))`).Scan(&running); err != nil {
		return fmt.Errorf("running workloads: %w", err)
	}
	var avg sql.NullFloat64
	if err := j.store.db.QueryRowContext(ctx, `
		SELECT avg_utilization FROM gpu_hourly_stats
		WHERE dimension_type = 'cluster' AND NOT no_data AND avg_utilization IS NOT NULL
		ORDER BY stat_hour DESC LIMIT 1`).Scan(&avg); err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cluster utilization: %w", err)
	}
	_, err = j.store.db.ExecContext(ctx, `
		INSERT INTO cluster_overview_cache
			(id, total_nodes, total_gpus, allocated_gpus, running_workloads, healthy_nodes, faulted_nodes, avg_utilization, updated_at)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (id) DO UPDATE SET
			total_nodes = EXCLUDED.total_nodes, total_gpus = EXCLUDED.total_gpus, allocated_gpus = EXCLUDED.allocated_gpus,
			running_workloads = EXCLUDED.running_workloads, healthy_nodes = EXCLUDED.healthy_nodes,
			faulted_nodes = EXCLUDED.faulted_nodes, avg_utilization = EXCLUDED.avg_utilization, updated_at = NOW()`,
		totalNodes, totalGPUs, allocGPUs, running, healthy, totalNodes-healthy, avg.Float64)
	if err != nil {
		return fmt.Errorf("upsert: %w", err)
	}
	klog.V(2).Infof("[statistics/overview] nodes %d/%d, gpus %d/%d, workloads %d", healthy, totalNodes, allocGPUs, totalGPUs, running)
	return nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

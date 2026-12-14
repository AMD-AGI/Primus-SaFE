/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/vmclient"
)

// The dimensions of gpu_hourly_stats.
const (
	DimensionCluster   = "cluster"
	DimensionWorkspace = "workspace"
	DimensionNamespace = "namespace"
	DimensionNode      = "node"
	DimensionWorkload  = "workload"

	clusterDimensionValue = "default"
	// hoursPerTick bounds the hours one tick catches up, so an outage is made up over a few ticks.
	hoursPerTick = 6
	// namespaceIdleAfter is how long after its last workload a namespace stops getting rows.
	namespaceIdleAfter = 7 * 24 * time.Hour
	// heldStates are the states of an instance whose GPUs count in the workload and namespace hours:
	// all but one still waiting and a Slurm run replaced by another, whose GPUs are the other's; a
	// state telemetry-gateway does not name, such as Unknown for a pod on a lost node, counts.
	heldStates = `wi.state NOT IN ('PENDING', 'SUPERSEDED')`
)

// Dimensions are the dimensions of gpu_hourly_stats, in the order they are computed.
var Dimensions = []string{DimensionCluster, DimensionWorkspace, DimensionNamespace, DimensionNode, DimensionWorkload}

// hourStats are the utilization statistics of one hour, in percent.
type hourStats struct {
	avg, p50, p90, p95 float64
}

// dimensionResult counts, for one hour of one dimension, the values that should have had samples
// and those that had. The hour is empty when expected is positive and measured is zero.
type dimensionResult struct {
	expected int
	measured int
}

func (r dimensionResult) empty() bool { return r.expected > 0 && r.measured == 0 }

// nodeWorkspaces maps each workspace to its nodes.
type nodeWorkspaces func(ctx context.Context) (map[string][]string, error)

// hourlyJob writes gpu_hourly_stats one hour at a time, by the five dimensions. It is Robust's
// aggregation job with three changes: an hour without samples is written as a no_data row, counted,
// and still moves the progress on; total_gpu_hours is written, as allocated GPUs times the hour; and
// workspaces come from the Node label SaFE sets, as nothing on the data plane writes
// workspace_node_mapping.
type hourlyJob struct {
	cfg        Config
	store      *store
	vm         *vmclient.Client
	workspaces nodeWorkspaces
	metrics    *metrics
	now        func() time.Time

	loaded       bool
	lastHourDone time.Time
	streaks      map[string]int
}

func (j *hourlyJob) run(ctx context.Context) {
	runEvery(ctx, j.cfg.Interval, j.tick)
}

// tick completes the hours from the one after the last done to the one before the current, at most
// hoursPerTick of them, and never further back than MaxBackfill. An hour that failed is tried again
// on the next tick; the later ones wait for it.
func (j *hourlyJob) tick(ctx context.Context) {
	if !j.loaded {
		if err := j.load(ctx); err != nil {
			j.metrics.jobErrors.WithLabelValues(jobHourly).Inc()
			klog.Errorf("[statistics/hourly] read the progress: %v", err)
			return
		}
	}
	current := j.now().UTC().Truncate(time.Hour)
	previous := current.Add(-time.Hour)
	next := previous
	if !j.lastHourDone.IsZero() {
		next = j.lastHourDone.Add(time.Hour)
	}
	if floor := current.Add(-j.cfg.MaxBackfill).Truncate(time.Hour); next.Before(floor) {
		klog.Warningf("[statistics/hourly] skipping the hours from %s to %s, past the backfill of %s",
			next.Format(time.RFC3339), floor.Format(time.RFC3339), j.cfg.MaxBackfill)
		next = floor
	}
	for n := 0; !next.After(previous) && n < hoursPerTick; n++ {
		if err := j.processHour(ctx, next); err != nil {
			j.metrics.jobErrors.WithLabelValues(jobHourly).Inc()
			klog.Errorf("[statistics/hourly] hour %s: %v", next.Format(time.RFC3339), err)
			return
		}
		next = next.Add(time.Hour)
	}
	j.metrics.lastSuccess.WithLabelValues(jobHourly).SetToCurrentTime()
}

func (j *hourlyJob) load(ctx context.Context) error {
	v, ok, err := j.store.state(ctx, lastHourDoneKey)
	if err != nil {
		return err
	}
	if ok {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			j.lastHourDone = t.UTC()
		}
	}
	j.streaks = map[string]int{}
	for _, d := range Dimensions {
		v, ok, err := j.store.state(ctx, emptyStreakKey(d))
		if err != nil {
			return err
		}
		if n, err := strconv.Atoi(v); ok && err == nil {
			j.streaks[d] = n
		}
		j.publishStreak(d)
	}
	j.loaded = true
	return nil
}

// processHour writes every dimension of the hour starting at start, then the progress. A failed
// query or write fails the hour, which is then done again whole; the writes are upserts.
func (j *hourlyJob) processHour(ctx context.Context, start time.Time) error {
	end := start.Add(time.Hour)
	capacity, err := j.store.gpuCapacityByNode(ctx)
	if err != nil {
		return fmt.Errorf("gpu capacity: %w", err)
	}
	allocated, err := j.store.allocatedGPUByNode(ctx, start, end)
	if err != nil {
		return fmt.Errorf("allocated gpus: %w", err)
	}
	for node, n := range allocated {
		if c := capacity[node]; c > 0 && n > c {
			allocated[node] = c
		}
	}
	steps := map[string]func(context.Context, time.Time, time.Time, map[string]int, map[string]int) (dimensionResult, error){
		DimensionCluster:   j.aggregateCluster,
		DimensionWorkspace: j.aggregateWorkspaces,
		DimensionNamespace: j.aggregateNamespaces,
		DimensionNode:      j.aggregateNodes,
		DimensionWorkload:  j.aggregateWorkloads,
	}
	results := map[string]dimensionResult{}
	for _, d := range Dimensions {
		r, err := steps[d](ctx, start, end, capacity, allocated)
		if err != nil {
			return fmt.Errorf("%s: %w", d, err)
		}
		results[d] = r
	}

	for _, d := range Dimensions {
		streak := 0
		if results[d].empty() {
			j.metrics.emptyHours.WithLabelValues(d).Inc()
			streak = j.streaks[d] + 1
			klog.Warningf("[statistics/hourly] %s: no sample in hour %s for %d values with GPUs (%d hours in a row)",
				d, start.Format(time.RFC3339), results[d].expected, streak)
		}
		if streak != j.streaks[d] {
			if err := j.store.setState(ctx, emptyStreakKey(d), strconv.Itoa(streak)); err != nil {
				return fmt.Errorf("save the empty streak of %s: %w", d, err)
			}
			j.streaks[d] = streak
		}
		j.publishStreak(d)
	}
	if err := j.store.setState(ctx, lastHourDoneKey, start.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("save the progress: %w", err)
	}
	j.lastHourDone = start
	j.metrics.hourDone.Set(float64(start.Unix()))
	klog.Infof("[statistics/hourly] hour %s done", start.Format(time.RFC3339))
	return nil
}

func (j *hourlyJob) publishStreak(d string) {
	j.metrics.emptyStreak.WithLabelValues(d).Set(float64(j.streaks[d]))
	noData := 0.0
	if j.streaks[d] >= j.cfg.EmptyHourAlert {
		noData = 1
	}
	j.metrics.noData.WithLabelValues(d).Set(noData)
}

func (j *hourlyJob) stepSeconds() int { return int(j.cfg.Step / time.Second) }

// lastStep is the last sample time of the hour ending at end: a range query includes its end, which
// belongs to the next hour.
func (j *hourlyJob) lastStep(end time.Time) time.Time { return end.Add(-j.cfg.Step) }

func (j *hourlyJob) rangeValues(ctx context.Context, query string, start, end time.Time) ([]float64, error) {
	points, err := j.vm.RangeQuery(ctx, query, start, j.lastStep(end), j.stepSeconds())
	if err != nil {
		return nil, err
	}
	return extractValues(points), nil
}

// aggregateCluster averages every GPU the cluster exposes; the cluster is always expected to report.
func (j *hourlyJob) aggregateCluster(ctx context.Context, start, end time.Time, capacity, allocated map[string]int) (dimensionResult, error) {
	vals, err := j.rangeValues(ctx, fmt.Sprintf(`avg(%s)`, j.cfg.Metrics.GPUUtilization), start, end)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("range query: %w", err)
	}
	total, alloc := sum(capacity), sum(allocated)
	r := dimensionResult{expected: 1}
	stats := statsOf(vals)
	if stats != nil {
		r.measured = 1
	}
	return r, j.upsertHourly(ctx, start, DimensionCluster, clusterDimensionValue, total, alloc, rate(alloc, total), float64(alloc), stats)
}

// aggregateWorkspaces averages the GPUs of each workspace's nodes. A workspace whose nodes have GPUs
// is expected to report, allocated or not: the exporter reports idle GPUs too.
func (j *hourlyJob) aggregateWorkspaces(ctx context.Context, start, end time.Time, capacity, allocated map[string]int) (dimensionResult, error) {
	byWorkspace, err := j.workspaces(ctx)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("list the workspaces' nodes: %w", err)
	}
	names := make([]string, 0, len(byWorkspace))
	for ws := range byWorkspace {
		names = append(names, ws)
	}
	sort.Strings(names)
	var r dimensionResult
	for _, ws := range names {
		nodes := byWorkspace[ws]
		total, alloc := 0, 0
		for _, n := range nodes {
			total += capacity[n]
			alloc += allocated[n]
		}
		query := fmt.Sprintf(`avg(%s{%s=~%s})`, j.cfg.Metrics.GPUUtilization, j.cfg.Metrics.NodeLabel, quoteAlternatives(nodes))
		vals, err := j.rangeValues(ctx, query, start, end)
		if err != nil {
			return r, fmt.Errorf("workspace %s: %w", ws, err)
		}
		stats := statsOf(vals)
		if total > 0 {
			r.expected++
		}
		if stats != nil {
			r.measured++
		} else if total == 0 {
			continue
		}
		if err := j.upsertHourly(ctx, start, DimensionWorkspace, ws, total, alloc, rate(alloc, total), float64(alloc), stats); err != nil {
			return r, err
		}
	}
	return r, nil
}

// aggregateNamespaces writes a row for every namespace a workload ran in during the last
// namespaceIdleAfter, so an idle one still has a continuous time axis: zero utilization when
// nothing was allocated, no_data when GPUs were allocated but nothing was attributed.
func (j *hourlyJob) aggregateNamespaces(ctx context.Context, start, end time.Time, _, _ map[string]int) (dimensionResult, error) {
	const kubernetesNamespace = `COALESCE(w.namespace, '') <> '' AND w.infra_type = 'kubernetes'`
	held, err := j.store.heldGPUs(ctx, "w.namespace", kubernetesNamespace+" AND "+heldStates, start, end)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("active namespaces: %w", err)
	}
	rows, err := j.store.db.QueryContext(ctx, `
		SELECT DISTINCT w.namespace FROM workload w
		JOIN workload_instance_reference ref ON ref.workload_uid = w.uid
		JOIN workload_instances wi ON wi.infra_type = ref.infra_type AND wi.instance_id = ref.instance_id
		WHERE `+rootFilter+` AND `+kubernetesNamespace+`
		  AND wi.start_time < $2
		  AND (wi.end_time IS NULL OR wi.end_time > $1)`, start.Add(-namespaceIdleAfter), end)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("namespaces: %w", err)
	}
	set := map[string]bool{}
	for ns := range held {
		set[ns] = true
	}
	for rows.Next() {
		var ns string
		if err := rows.Scan(&ns); err != nil {
			rows.Close()
			return dimensionResult{}, err
		}
		set[ns] = true
	}
	rows.Close()
	names := make([]string, 0, len(set))
	for ns := range set {
		names = append(names, ns)
	}
	sort.Strings(names)

	var r dimensionResult
	for _, ns := range names {
		query := fmt.Sprintf(`avg(%s{%s=%s})`, j.cfg.Metrics.WorkloadGPUUtilization, j.cfg.Metrics.WorkloadNamespaceLabel, strconv.Quote(ns))
		vals, err := j.rangeValues(ctx, query, start, end)
		if err != nil {
			return r, fmt.Errorf("namespace %s: %w", ns, err)
		}
		use := held[ns]
		stats := statsOf(vals)
		if use.peak > 0 {
			r.expected++
		}
		switch {
		case stats != nil:
			r.measured++
		case use.peak == 0:
			stats = &hourStats{}
		}
		if err := j.upsertHourly(ctx, start, DimensionNamespace, ns, 0, use.peak, 0, use.hours, stats); err != nil {
			return r, err
		}
	}
	return r, nil
}

// aggregateNodes buckets the per-GPU series by node in one query. A node with GPUs but no sample
// is written as no_data.
func (j *hourlyJob) aggregateNodes(ctx context.Context, start, end time.Time, capacity, allocated map[string]int) (dimensionResult, error) {
	label := j.cfg.Metrics.NodeLabel
	series, err := j.vm.RangeQueryMulti(ctx, fmt.Sprintf(`avg by (%s) (%s)`, label, j.cfg.Metrics.GPUUtilization),
		start, j.lastStep(end), j.stepSeconds(), label)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("range query: %w", err)
	}
	set := map[string]bool{}
	for node := range series {
		if node != "" && node != "__all__" {
			set[node] = true
		}
	}
	for node, n := range capacity {
		if n > 0 {
			set[node] = true
		}
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	var r dimensionResult
	for _, node := range names {
		total, alloc := capacity[node], allocated[node]
		stats := statsOf(extractValues(series[node]))
		if total > 0 {
			r.expected++
		}
		if stats != nil {
			r.measured++
		}
		if err := j.upsertHourly(ctx, start, DimensionNode, node, total, alloc, rate(alloc, total), float64(alloc), stats); err != nil {
			return r, err
		}
	}
	return r, nil
}

// aggregateWorkloads writes each top workload that ran in the hour; one that held GPUs but has no
// attributed sample is written as no_data, one without GPUs and samples not at all.
func (j *hourlyJob) aggregateWorkloads(ctx context.Context, start, end time.Time, _, _ map[string]int) (dimensionResult, error) {
	held, err := j.store.heldGPUs(ctx, "w.uid", heldStates, start, end)
	if err != nil {
		return dimensionResult{}, fmt.Errorf("list workloads: %w", err)
	}
	uids := make([]string, 0, len(held))
	for uid := range held {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	var r dimensionResult
	for _, uid := range uids {
		query := fmt.Sprintf(`avg(%s{%s=%s})`, j.cfg.Metrics.WorkloadGPUUtilization, j.cfg.Metrics.WorkloadUIDLabel, strconv.Quote(uid))
		vals, err := j.rangeValues(ctx, query, start, end)
		if err != nil {
			return r, fmt.Errorf("workload %s: %w", uid, err)
		}
		stats := statsOf(vals)
		use := held[uid]
		if use.peak > 0 {
			r.expected++
		}
		if stats != nil {
			r.measured++
		} else if use.peak == 0 {
			continue
		}
		if err := j.upsertHourly(ctx, start, DimensionWorkload, uid, 0, use.peak, 0, use.hours, stats); err != nil {
			return r, err
		}
	}
	return r, nil
}

// upsertHourly writes one row; nil stats is an hour without samples, written with no_data set and
// no utilization.
func (j *hourlyJob) upsertHourly(ctx context.Context, hour time.Time, dimension, value string,
	total, allocated int, allocationRate, gpuHours float64, stats *hourStats) error {
	var avg, p50, p90, p95 any
	if stats != nil {
		avg, p50, p90, p95 = stats.avg, stats.p50, stats.p90, stats.p95
	}
	_, err := j.store.db.ExecContext(ctx, `
		INSERT INTO gpu_hourly_stats
			(dimension_type, dimension_value, stat_hour, total_gpus, allocated_gpus, allocation_rate,
			 avg_utilization, p50_utilization, p90_utilization, p95_utilization, total_gpu_hours, no_data)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (dimension_type, dimension_value, stat_hour) DO UPDATE SET
			total_gpus = EXCLUDED.total_gpus,
			allocated_gpus = EXCLUDED.allocated_gpus,
			allocation_rate = EXCLUDED.allocation_rate,
			avg_utilization = EXCLUDED.avg_utilization,
			p50_utilization = EXCLUDED.p50_utilization,
			p90_utilization = EXCLUDED.p90_utilization,
			p95_utilization = EXCLUDED.p95_utilization,
			total_gpu_hours = EXCLUDED.total_gpu_hours,
			no_data = EXCLUDED.no_data`,
		dimension, value, hour, total, allocated, allocationRate, avg, p50, p90, p95, gpuHours, stats == nil)
	if err != nil {
		return fmt.Errorf("upsert %s %s: %w", dimension, value, err)
	}
	return nil
}

// --- statistics helpers ---

func extractValues(points []vmclient.DataPoint) []float64 {
	vals := make([]float64, 0, len(points))
	for _, p := range points {
		if !math.IsNaN(p.Value) && !math.IsInf(p.Value, 0) {
			vals = append(vals, p.Value)
		}
	}
	return vals
}

// statsOf is nil for no values.
func statsOf(vals []float64) *hourStats {
	if len(vals) == 0 {
		return nil
	}
	sorted := append([]float64(nil), vals...)
	sort.Float64s(sorted)
	total := 0.0
	for _, v := range sorted {
		total += v
	}
	return &hourStats{
		avg: total / float64(len(sorted)),
		p50: percentile(sorted, 0.50),
		p90: percentile(sorted, 0.90),
		p95: percentile(sorted, 0.95),
	}
}

// percentile is the nearest-rank percentile of sorted values.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[min(max(idx, 0), len(sorted)-1)]
}

func sum(m map[string]int) int {
	total := 0
	for _, v := range m {
		total += v
	}
	return total
}

func rate(allocated, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(allocated) / float64(total) * 100
}

// quoteAlternatives is a quoted regular expression matching exactly the given values.
func quoteAlternatives(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = regexp.QuoteMeta(v)
	}
	return strconv.Quote(strings.Join(quoted, "|"))
}

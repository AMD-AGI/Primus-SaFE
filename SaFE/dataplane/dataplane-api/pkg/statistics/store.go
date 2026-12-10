/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package statistics

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// store is the robust database as the statistics module reads and writes it. Its tables belong to
// telemetry-gateway's migrations.
type store struct {
	db *sql.DB
}

// rootFilter keeps the top workload of each chain: the SaFE Workload when SaFE submitted it, the
// top object on the cluster otherwise.
const rootFilter = `w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid) AND w.deleted_at IS NULL`

// workloadRef is a top workload as the objects name and describe it.
type workloadRef struct {
	uid       string
	name      string
	namespace string
	// safe is set for a SaFE Workload, whose uid is SaFE's.
	safe bool
	// child is the uid of the newest object directly under the workload: for a SaFE Workload, the
	// object on the cluster.
	child string
}

// runningWorkloads lists the top workloads with a running instance.
func (s *store) runningWorkloads(ctx context.Context) ([]workloadRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(w.name, ''), COALESCE(w.namespace, ''),
		       (COALESCE(w.origin, '') = 'primus-safe' OR COALESCE(w.kind, '') = 'Workload'),
		       COALESCE((SELECT c.uid FROM workload c
		                 WHERE c.parent_uid = w.uid AND c.deleted_at IS NULL
		                 ORDER BY c.created_at DESC LIMIT 1), '')
		FROM workload w
		WHERE `+rootFilter+`
		  AND EXISTS (SELECT 1 FROM workload_instance_reference r
		              JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		              WHERE r.workload_uid = w.uid AND wi.state = 'RUNNING')
		ORDER BY w.uid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workloadRef
	for rows.Next() {
		var w workloadRef
		if err := rows.Scan(&w.uid, &w.name, &w.namespace, &w.safe, &w.child); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// workloadEnds returns when each of uids ended: the last end of its instances. A workload without
// an ended instance has no entry.
func (s *store) workloadEnds(ctx context.Context, uids []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.workload_uid, MAX(wi.end_time)
		FROM workload_instance_reference r
		JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE r.workload_uid = ANY($1) AND wi.end_time IS NOT NULL
		GROUP BY r.workload_uid`, pq.Array(uids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var end time.Time
		if err := rows.Scan(&uid, &end); err != nil {
			return nil, err
		}
		out[uid] = end
	}
	return out, rows.Err()
}

// gpuCapacityByNode is each node's active GPUs as device-exporter reports them; a device that has
// not reported for 5 minutes is inactive.
func (s *store) gpuCapacityByNode(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT node_name, COUNT(*) FROM device
		WHERE device_type = 'gpu' AND status = 'active'
		GROUP BY node_name`)
	if err != nil {
		return nil, err
	}
	return scanCounts(rows)
}

// allocatedGPUByNode is the distinct GPUs bound to a workload on each node at some time in
// [start, end), or now when both are zero; the same bindings telemetry is attributed by.
func (s *store) allocatedGPUByNode(ctx context.Context, start, end time.Time) (map[string]int, error) {
	q := `SELECT b.node_name, COUNT(DISTINCT b.device_id)
		FROM workload_instance_device b
		JOIN device d ON d.id = b.device_id AND d.device_type = 'gpu'
		WHERE `
	var args []any
	if start.IsZero() && end.IsZero() {
		q += `b.end_at IS NULL`
	} else {
		q += `b.start_at < $2 AND (b.end_at IS NULL OR b.end_at > $1)`
		args = append(args, start, end)
	}
	rows, err := s.db.QueryContext(ctx, q+` GROUP BY b.node_name`, args...)
	if err != nil {
		return nil, err
	}
	return scanCounts(rows)
}

func scanCounts(rows *sql.Rows) (map[string]int, error) {
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		if name != "" {
			out[name] = n
		}
	}
	return out, rows.Err()
}

// nodeStatistic is one row of node_statistic.
type nodeStatistic struct {
	node      string
	total     int
	allocated int
	avg3h     *float64
	current   *float64
}

func (s *store) upsertNodeStatistics(ctx context.Context, rows []nodeStatistic) error {
	for _, r := range rows {
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO node_statistic (node_name, total_gpus, allocated_gpus, avg_utilization_3h, current_utilization, updated_at)
			VALUES ($1, $2, $3, $4, $5, NOW())
			ON CONFLICT (node_name) DO UPDATE SET
				total_gpus = EXCLUDED.total_gpus,
				allocated_gpus = EXCLUDED.allocated_gpus,
				avg_utilization_3h = EXCLUDED.avg_utilization_3h,
				current_utilization = EXCLUDED.current_utilization,
				updated_at = NOW()`,
			r.node, r.total, r.allocated, nullFloat(r.avg3h), nullFloat(r.current)); err != nil {
			return fmt.Errorf("node_statistic %s: %w", r.node, err)
		}
	}
	return nil
}

// upsertCurrentUtilization writes the 15-minute average of running workloads. It touches only the
// current columns, so the statistics of a run are left to the end of the run.
func (s *store) upsertCurrentUtilization(ctx context.Context, current map[string]float64) error {
	for uid, v := range current {
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO workload_statistic (workload_id, avg_utilization, current_utilization, current_updated_at, updated_at)
			VALUES ($1, NULL, $2, NOW(), NOW())
			ON CONFLICT (workload_id) DO UPDATE SET
				current_utilization = EXCLUDED.current_utilization,
				current_updated_at = NOW()`, uid, v); err != nil {
			return fmt.Errorf("workload_statistic %s: %w", uid, err)
		}
	}
	return nil
}

func nullFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

// --- progress of the hourly statistics, in aggregation_state ---

const lastHourDoneKey = "last_hour_done"

func emptyStreakKey(dimension string) string { return "empty_streak:" + dimension }

func (s *store) state(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM aggregation_state WHERE key = $1`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *store) setState(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO aggregation_state (key, value, updated_at) VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = NOW()`, key, value)
	return err
}

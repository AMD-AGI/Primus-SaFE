/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// The dimensions of GET /gpu-aggregation/{dimension}/hourly-stats.
var hourlyDimensions = map[string]bool{"cluster": true, "workspace": true, "namespace": true, "node": true, "workload": true}

// Paging of the hourly statistics, as robust-api's.
const (
	DefaultHourlyPageSize = 50
	MaxHourlyPageSize     = 10000
	// MaxHourlyOffset bounds the rows a page may skip.
	MaxHourlyOffset = 1_000_000
	lensCodeOK      = 2000
)

// LensMeta is the meta object of the envelope robust-api answered in and lens-compat passed to the
// console unchanged.
type LensMeta struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

// HourlyStatsRow is one hour of one dimension value. Utilization is in percent, 0 to 100; it is
// null, and no_data is set, for an hour that had GPUs to measure but no sample.
type HourlyStatsRow struct {
	DimensionValue string   `json:"dimension_value"`
	StatHour       string   `json:"stat_hour"`
	AvgUtilization *float64 `json:"avg_utilization"`
	P50Utilization *float64 `json:"p50_utilization"`
	P90Utilization *float64 `json:"p90_utilization"`
	P95Utilization *float64 `json:"p95_utilization"`
	TotalGpus      int      `json:"total_gpus"`
	AllocatedGpus  int      `json:"allocated_gpus"`
	AllocationRate float64  `json:"allocation_rate"`
	TotalGpuHours  float64  `json:"total_gpu_hours"`
	NoData         bool     `json:"no_data"`
}

// HourlyStatsPage is the data of the hourly statistics, robust-api's paginated object.
type HourlyStatsPage struct {
	Total      int              `json:"total"`
	Page       int              `json:"page"`
	PageSize   int              `json:"page_size"`
	TotalPages int              `json:"total_pages"`
	Data       []HourlyStatsRow `json:"data"`
}

// HourlyStatsResponse is the body of GET /gpu-aggregation/{dimension}/hourly-stats: lens-compat's
// hourly-stats body, which the console reads as data.data, plus server_time.
type HourlyStatsResponse struct {
	Envelope LensMeta        `json:"meta"`
	Data     HourlyStatsPage `json:"data"`
	Meta
}

// Overview is the cluster overview the statistics module keeps every 5 minutes.
type Overview struct {
	TotalNodes       int     `json:"total_nodes"`
	TotalGpus        int     `json:"total_gpus"`
	AllocatedGpus    int     `json:"allocated_gpus"`
	RunningWorkloads int     `json:"running_workloads"`
	HealthyNodes     int     `json:"healthy_nodes"`
	FaultedNodes     int     `json:"faulted_nodes"`
	AvgUtilization   float64 `json:"avg_utilization"`
	UpdatedAt        string  `json:"updated_at"`
}

// OverviewResponse is the body of GET /gpu-aggregation/overview; data is null until the overview is
// first computed.
type OverviewResponse struct {
	Envelope LensMeta  `json:"meta"`
	Data     *Overview `json:"data"`
	Meta
}

// hourlyQuery is a validated hourly-stats request.
type hourlyQuery struct {
	dimension  string
	start, end time.Time
	page, size int
	orderBy    string
	desc       bool
	// value selects one dimension value; for workloads, name and namespace select by the
	// workload's name, which is the SaFE workload id.
	value, name, namespace string
}

func parseHourlyQuery(r *http.Request) (hourlyQuery, error) {
	q := r.URL.Query()
	h := hourlyQuery{dimension: r.PathValue("dimension"), page: 1, size: DefaultHourlyPageSize, orderBy: "stat_hour", desc: true}
	if !hourlyDimensions[h.dimension] {
		return h, notFound("no dimension %q; one of cluster, workspace, namespace, node, workload", h.dimension)
	}
	var err error
	for _, name := range []string{"start_time", "end_time"} {
		if q.Get(name) == "" {
			return h, invalidArgument("%s is required", name)
		}
	}
	if h.start, err = parseTime(q, "start_time"); err != nil {
		return h, err
	}
	if h.end, err = parseTime(q, "end_time"); err != nil {
		return h, err
	}
	if h.end.Before(h.start) {
		return h, invalidArgument("end_time %s is before start_time %s", q.Get("end_time"), q.Get("start_time"))
	}
	for name, dst := range map[string]*int{"page": &h.page, "page_size": &h.size} {
		if s := q.Get(name); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil {
				return h, invalidArgument("%s %q is not an integer", name, s)
			}
			*dst = n
		}
	}
	if h.page <= 0 {
		h.page = 1
	}
	if h.size <= 0 || h.size > MaxHourlyPageSize {
		h.size = DefaultHourlyPageSize
	}
	if h.page-1 > MaxHourlyOffset/h.size {
		return h, invalidArgument("page %d of %d rows skips more than %d rows", h.page, h.size, MaxHourlyOffset)
	}
	switch q.Get("order_by") {
	case "utilization":
		h.orderBy = "avg_utilization"
	case "allocated_gpu_count":
		h.orderBy = "allocated_gpus"
	}
	h.desc = q.Get("order_direction") != "asc"
	switch h.dimension {
	case "workspace":
		h.value = q.Get("workspace")
		if h.value == "" {
			h.value = q.Get("namespace")
		}
	case "namespace":
		h.value = q.Get("namespace")
	case "node":
		h.value = q.Get("node")
	case "workload":
		h.name, h.namespace = q.Get("workload_name"), q.Get("namespace")
	}
	return h, nil
}

// handleHourlyStats answers as lens-compat's hourly-stats did. A workload's rows are kept under its
// top uid, the SaFE workload's uid; workload_name selects them by the workload's name, as the
// console sends the SaFE workload id, and also selects a uid given as the name. With a namespace,
// both match only a workload of that namespace, so a name that is another namespace's uid does not
// read that workload's rows.
func (a *API) handleHourlyStats(w http.ResponseWriter, r *http.Request) {
	h, err := parseHourlyQuery(r)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	var f where
	f.add("dimension_type = ?", h.dimension)
	f.add("stat_hour >= ?", h.start)
	f.add("stat_hour <= ?", h.end)
	f.eq("dimension_value", h.value)
	const topWorkload = `SELECT w.uid FROM workload w WHERE w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)`
	switch {
	case h.name != "" && h.namespace != "":
		f.add("dimension_value IN ("+topWorkload+" AND (w.name = ? OR w.uid = ?) AND w.namespace = ?)", h.name, h.name, h.namespace)
	case h.name != "":
		f.add("(dimension_value = ? OR dimension_value IN ("+topWorkload+" AND w.name = ?))", h.name, h.name)
	case h.namespace != "":
		f.add("dimension_value IN ("+topWorkload+" AND w.namespace = ?)", h.namespace)
	}
	direction := "DESC"
	if !h.desc {
		direction = "ASC"
	}
	query := `SELECT dimension_value, stat_hour, avg_utilization, p50_utilization, p90_utilization, p95_utilization,
	       COALESCE(total_gpus, 0), COALESCE(allocated_gpus, 0), COALESCE(allocation_rate, 0), COALESCE(total_gpu_hours, 0), no_data
	FROM gpu_hourly_stats` + f.sql() +
		fmt.Sprintf(" ORDER BY %s %s NULLS LAST, stat_hour DESC, dimension_value LIMIT %d OFFSET %d", h.orderBy, direction, h.size, (h.page-1)*h.size)

	resp := &HourlyStatsResponse{Envelope: LensMeta{Code: lensCodeOK}, Data: HourlyStatsPage{Page: h.page, PageSize: h.size, Data: []HourlyStatsRow{}}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM gpu_hourly_stats"+f.sql(), f.args...).Scan(&resp.Data.Total); err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, query, f.args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				row                HourlyStatsRow
				hour               time.Time
				avg, p50, p90, p95 sql.NullFloat64
			)
			if err := rows.Scan(&row.DimensionValue, &hour, &avg, &p50, &p90, &p95,
				&row.TotalGpus, &row.AllocatedGpus, &row.AllocationRate, &row.TotalGpuHours, &row.NoData); err != nil {
				return err
			}
			row.StatHour = hour.UTC().Format(time.RFC3339)
			row.AvgUtilization, row.P50Utilization, row.P90Utilization, row.P95Utilization =
				percent(avg), percent(p50), percent(p90), percent(p95)
			resp.Data.Data = append(resp.Data.Data, row)
		}
		return rows.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if resp.Data.Total > 0 {
		resp.Data.TotalPages = (resp.Data.Total + h.size - 1) / h.size
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// percent keeps a stored utilization within 0 to 100; null stays null.
func percent(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	p := min(max(v.Float64, 0), 100)
	return &p
}

func (a *API) handleOverview(w http.ResponseWriter, r *http.Request) {
	resp := &OverviewResponse{Envelope: LensMeta{Code: lensCodeOK}}
	err := a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		var (
			o       Overview
			avg     sql.NullFloat64
			updated time.Time
		)
		err := db.QueryRowContext(ctx, `SELECT COALESCE(total_nodes, 0), COALESCE(total_gpus, 0), COALESCE(allocated_gpus, 0),
		       COALESCE(running_workloads, 0), COALESCE(healthy_nodes, 0), COALESCE(faulted_nodes, 0), avg_utilization, updated_at
		FROM cluster_overview_cache WHERE id = 1`).Scan(&o.TotalNodes, &o.TotalGpus, &o.AllocatedGpus, &o.RunningWorkloads,
			&o.HealthyNodes, &o.FaultedNodes, &avg, &updated)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if p := percent(avg); p != nil {
			o.AvgUtilization = *p
		}
		o.UpdatedAt = formatTime(updated)
		resp.Data = &o
		return nil
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

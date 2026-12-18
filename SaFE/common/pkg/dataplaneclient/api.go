/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package dataplaneclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ListWorkloads returns one page of workloads, newest first.
func (c *Client) ListWorkloads(ctx context.Context, opts ListWorkloadsOptions) (*WorkloadList, error) {
	q := url.Values{}
	set(q, "id", opts.ID)
	set(q, "name", opts.Name)
	set(q, "namespace", opts.Namespace)
	set(q, "workspace", opts.Workspace)
	set(q, "kind", opts.Kind)
	set(q, "phase", opts.Phase)
	setPage(q, opts.Start, opts.End, opts.Limit, opts.Continue)
	out := &WorkloadList{}
	if err := c.call(ctx, http.MethodGet, "/workloads", q, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetWorkload returns the workload key names: its SaFE id, its SaFE uid or the uid of its object in
// the cluster.
func (c *Client) GetWorkload(ctx context.Context, key string) (*WorkloadResponse, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	out := &WorkloadResponse{}
	if err := c.call(ctx, http.MethodGet, "/workloads/"+key, nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListWorkloadInstances returns the pods of the workload key names, as GetWorkload resolves it.
func (c *Client) ListWorkloadInstances(ctx context.Context, key string) (*InstanceList, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	out := &InstanceList{}
	if err := c.call(ctx, http.MethodGet, "/workloads/"+key+"/instances", nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTrainingMetrics returns the data sources and metric names of the training points of the
// workload key names, as GetWorkload resolves it.
func (c *Client) GetTrainingMetrics(ctx context.Context, key string) (*TrainingMetrics, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	out := &TrainingMetrics{}
	if err := c.call(ctx, http.MethodGet, "/workloads/"+key+"/training/metrics", nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListTrainingPoints returns one page of the training points of the workload key names, by
// iteration, the newest first with opts.Order OrderDesc.
func (c *Client) ListTrainingPoints(ctx context.Context, key string, opts TrainingPointsOptions) (*TrainingPoints, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	q := url.Values{}
	set(q, "source", opts.Source)
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	set(q, "order", opts.Order)
	set(q, "metrics", strings.Join(opts.Metrics, ","))
	set(q, "continue", opts.Continue)
	out := &TrainingPoints{}
	if err := c.call(ctx, http.MethodGet, "/workloads/"+key+"/training/points", q, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListEvents returns one page of Kubernetes events, newest first.
func (c *Client) ListEvents(ctx context.Context, opts ListEventsOptions) (*EventList, error) {
	q := url.Values{}
	set(q, "workload", opts.Workload)
	set(q, "namespace", opts.Namespace)
	set(q, "pod_uid", opts.PodUID)
	set(q, "pod_name", opts.PodName)
	set(q, "involved_kind", opts.InvolvedKind)
	set(q, "involved_name", opts.InvolvedName)
	set(q, "reason", opts.Reason)
	setPage(q, opts.Start, opts.End, opts.Limit, opts.Continue)
	out := &EventList{}
	if err := c.call(ctx, http.MethodGet, "/events", q, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListAlerts returns one page of the firings of alerts, newest first.
func (c *Client) ListAlerts(ctx context.Context, opts ListAlertsOptions) (*AlertList, error) {
	q := url.Values{}
	if opts.Latest {
		q.Set("latest", "true")
	}
	set(q, "status", opts.Status)
	set(q, "severity", opts.Severity)
	set(q, "source", opts.Source)
	set(q, "alert_name", opts.AlertName)
	set(q, "node", opts.Node)
	set(q, "workload", opts.Workload)
	set(q, "fingerprint", opts.Fingerprint)
	setPage(q, opts.Start, opts.End, opts.Limit, opts.Continue)
	out := &AlertList{}
	if err := c.call(ctx, http.MethodGet, "/alerts", q, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetAlert returns one firing of an alert by its id.
func (c *Client) GetAlert(ctx context.Context, id int64) (*AlertResponse, error) {
	if id <= 0 {
		return nil, fmt.Errorf("dataplaneclient: %d is not an alert id", id)
	}
	out := &AlertResponse{}
	if err := c.call(ctx, http.MethodGet, "/alerts/"+strconv.FormatInt(id, 10), nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// SearchLogs runs req.Body as an OpenSearch _search over the daily indices of req.Kind.
func (c *Client) SearchLogs(ctx context.Context, req LogSearchRequest) (*LogSearchResponse, error) {
	req.Start, req.End = req.Start.UTC(), req.End.UTC()
	out := &LogSearchResponse{}
	if err := c.call(ctx, http.MethodPost, "/logs/search", nil, req, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetRetention returns how long each data class is kept and its earliest data.
func (c *Client) GetRetention(ctx context.Context) (*Retention, error) {
	out := &Retention{}
	if err := c.call(ctx, http.MethodGet, "/retention", nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetGPUHourlyStats returns one page of the hourly GPU statistics of dimension: cluster, workspace,
// namespace, node or workload.
func (c *Client) GetGPUHourlyStats(ctx context.Context, dimension string, opts HourlyStatsOptions) (*HourlyStatsResponse, error) {
	switch dimension {
	case DimensionCluster, DimensionWorkspace, DimensionNamespace, DimensionNode, DimensionWorkload:
	default:
		return nil, fmt.Errorf("dataplaneclient: %q is not a dimension", dimension)
	}
	if opts.Start.IsZero() || opts.End.IsZero() {
		return nil, fmt.Errorf("dataplaneclient: hourly statistics need a start and an end")
	}
	q := url.Values{}
	q.Set("start_time", opts.Start.UTC().Format(time.RFC3339))
	q.Set("end_time", opts.End.UTC().Format(time.RFC3339))
	set(q, "namespace", opts.Namespace)
	set(q, "workspace", opts.Workspace)
	set(q, "node", opts.Node)
	set(q, "workload_name", opts.WorkloadName)
	set(q, "order_by", opts.OrderBy)
	set(q, "order_direction", opts.OrderDirection)
	if opts.Page > 0 {
		q.Set("page", strconv.Itoa(opts.Page))
	}
	if opts.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(opts.PageSize))
	}
	out := &HourlyStatsResponse{}
	if err := c.call(ctx, http.MethodGet, "/gpu-aggregation/"+dimension+"/hourly-stats", q, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetGPUOverview returns the cluster overview.
func (c *Client) GetGPUOverview(ctx context.Context) (*GPUOverviewResponse, error) {
	out := &GPUOverviewResponse{}
	if err := c.call(ctx, http.MethodGet, "/gpu-aggregation/overview", nil, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

func set(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

func setPage(q url.Values, start, end time.Time, limit int, cont string) {
	if !start.IsZero() {
		q.Set("start", start.UTC().Format(time.RFC3339Nano))
	}
	if !end.IsZero() {
		q.Set("end", end.UTC().Format(time.RFC3339Nano))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	set(q, "continue", cont)
}

// validKey keeps a workload key one path segment.
func validKey(key string) error {
	if key == "" || key == "." || key == ".." || strings.ContainsAny(key, "/?#") {
		return fmt.Errorf("dataplaneclient: %q is not a workload id or uid", key)
	}
	return nil
}

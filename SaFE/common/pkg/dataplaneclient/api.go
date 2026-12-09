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

// GPUWindowBatchSize is the most workload uids dataplane-api takes in one window request.
const GPUWindowBatchSize = 200

// GPUWindow sends one window request of at most GPUWindowBatchSize uids.
func (c *Client) GPUWindow(ctx context.Context, req GPUWindowRequest) (*GPUWindowResponse, error) {
	out := &GPUWindowResponse{}
	if err := c.call(ctx, http.MethodPost, "/workloads/gpu-utilization/window", nil, req, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetWorkloadGPUWindow returns the GPU utilization of uids over window, sampled every step, in
// requests of at most GPUWindowBatchSize uids. Workloads without data are absent. It is
// robustclient's method of the same name over dataplane-api.
func (c *Client) GetWorkloadGPUWindow(ctx context.Context, uids []string, window, step string) ([]WorkloadGPUWindow, error) {
	var out []WorkloadGPUWindow
	for start := 0; start < len(uids); start += GPUWindowBatchSize {
		resp, err := c.GPUWindow(ctx, GPUWindowRequest{WorkloadUIDs: uids[start:min(start+GPUWindowBatchSize, len(uids))], Window: window, Step: step})
		if err != nil {
			return nil, err
		}
		out = append(out, resp.Workloads...)
	}
	return out, nil
}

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

// ListEvents returns one page of Kubernetes events, newest first.
func (c *Client) ListEvents(ctx context.Context, opts ListEventsOptions) (*EventList, error) {
	q := url.Values{}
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

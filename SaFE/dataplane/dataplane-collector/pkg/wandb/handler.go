/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package wandb receives wandb.log() hook data from the wandb-exporter Python library
// and stores it in training_performance (data_source="wandb").
package wandb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

// LogsRequest is sent by wandb-exporter for wandb.log() calls.
type LogsRequest struct {
	Source      string     `json:"source"`
	WorkloadUID string     `json:"workload_uid,omitempty"`
	PodUID      string     `json:"pod_uid,omitempty"`
	PodName     string     `json:"pod_name"`
	RunID       string     `json:"run_id"`
	Logs        []WandBLog `json:"logs"`
	Timestamp   float64    `json:"timestamp"`
}

// WandBLog is a single wandb.log() call.
type WandBLog struct {
	Step      int64                  `json:"step"`
	Timestamp float64                `json:"timestamp"`
	Data      map[string]interface{} `json:"data"` // all wandb.log() key-values
}

// MetricsRequest is an alternative structured metrics format.
type MetricsRequest struct {
	Source      string        `json:"source"`
	WorkloadUID string        `json:"workload_uid,omitempty"`
	PodUID      string        `json:"pod_uid,omitempty"`
	PodName     string        `json:"pod_name"`
	RunID       string        `json:"run_id"`
	Metrics     []WandBMetric `json:"metrics"`
	Timestamp   float64       `json:"timestamp"`
}

// WandBMetric is a single named metric with step.
type WandBMetric struct {
	Name      string            `json:"name"`
	Value     float64           `json:"value"`
	Step      int64             `json:"step"`
	Timestamp float64           `json:"timestamp"`
	Tags      map[string]string `json:"tags"`
}

// Handler receives WandB data and stores it.
type Handler struct {
	perfDB   *performance.DB
	received atomic.Int64
	stored   atomic.Int64
}

// NewHandler creates a WandB handler.
func NewHandler(perfDB *performance.DB) *Handler {
	return &Handler{perfDB: perfDB}
}

// HandleLogs processes wandb.log() hook payloads.
// Route: POST /api/v1/wandb/logs
func (h *Handler) HandleLogs(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), bodyErrorStatus(err))
		return
	}
	var req LogsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.received.Add(int64(len(req.Logs)))

	workloadUID := req.WorkloadUID
	if workloadUID == "" {
		workloadUID = req.PodUID
	}
	if workloadUID == "" {
		workloadUID = req.PodName
	}

	stored := 0
	for _, log := range req.Logs {
		if err := h.storeLogs(r.Context(), workloadUID, req.RunID, &log); err != nil {
			klog.V(1).Infof("WandB: store failed: %v", err)
		} else {
			stored++
		}
	}
	h.stored.Add(int64(stored))

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"received":%d,"stored":%d}`, len(req.Logs), stored)
}

// HandleMetrics processes structured metric payloads.
// Route: POST /api/v1/wandb/metrics
func (h *Handler) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), bodyErrorStatus(err))
		return
	}
	var req MetricsRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.received.Add(int64(len(req.Metrics)))

	workloadUID := req.WorkloadUID
	if workloadUID == "" {
		workloadUID = req.PodUID
	}

	stored := 0
	for _, m := range req.Metrics {
		rec := &performance.Record{
			WorkloadID: workloadUID,
			DataSource: performance.DataSourceWandB,
			Iteration:  int(m.Step),
			Serial:     1,
			Performance: map[string]any{
				m.Name: m.Value,
			},
		}
		if err := h.perfDB.Upsert(r.Context(), rec); err != nil {
			klog.V(1).Infof("WandB metrics: upsert failed: %v", err)
		} else {
			stored++
		}
	}
	h.stored.Add(int64(stored))

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"received":%d,"stored":%d}`, len(req.Metrics), stored)
}

// HandleStats returns handler statistics.
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "received_total: %d\nstored_total: %d\n",
		h.received.Load(), h.stored.Load())
}

func (h *Handler) storeLogs(ctx context.Context, workloadUID, runID string, log *WandBLog) error {
	if len(log.Data) == 0 {
		return nil
	}

	perf := make(map[string]any, len(log.Data)+2)
	for k, v := range log.Data {
		perf[k] = v
	}
	perf["run_id"] = runID
	perf["step"] = log.Step

	rec := &performance.Record{
		WorkloadID:  workloadUID,
		DataSource:  performance.DataSourceWandB,
		Iteration:   int(log.Step),
		Serial:      1,
		Performance: perf,
	}

	return h.perfDB.Upsert(ctx, rec)
}

// bodyErrorStatus is the status of a failed read of a request body: 413 for one over the server's
// max_body_bytes, 400 otherwise.
func bodyErrorStatus(err error) int {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

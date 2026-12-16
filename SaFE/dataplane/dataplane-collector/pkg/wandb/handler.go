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
	"sync"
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
	failed   atomic.Int64

	// serialsMu is held while a run's serial is looked up and assigned, so two new runs of a workload
	// that start together do not both take the next serial.
	serialsMu sync.Mutex
	// serials are the serials of the runs seen, by workload and run id, and next, by workload, the
	// serial after the largest assigned here, which the database does not know until it is written.
	serials map[[2]string]int
	next    map[string]int
}

// maxRunSerials bounds the runs whose serials are kept; past it they are forgotten, and a run seen again
// is looked up in the database, where its points are by then.
const maxRunSerials = 10000

// NewHandler creates a WandB handler.
func NewHandler(perfDB *performance.DB) *Handler {
	return &Handler{perfDB: perfDB}
}

// errWriteFailed marks a failure of the database rather than of the request.
var errWriteFailed = errors.New("write failed")

// retryAfterFailedWrite is the Retry-After, in seconds, of the 503 for a write the database failed.
const retryAfterFailedWrite = "5"

// target is what a request's points are stored under: the workload, its root when the request names a
// pod, and the serial of the request's run.
func (h *Handler) target(ctx context.Context, workloadUID, podUID, podName, runID string) (string, int, int, error) {
	if workloadUID == "" {
		if podUID == "" && podName == "" {
			return "", 0, http.StatusBadRequest, errors.New("workload_uid, pod_uid or pod_name is required")
		}
		root, err := h.perfDB.WorkloadOfPod(ctx, podUID, podName)
		if errors.Is(err, performance.ErrUnknownPod) {
			return "", 0, http.StatusNotFound, fmt.Errorf("pod %q (uid %q) is not a known workload instance", podName, podUID)
		}
		if err != nil {
			return "", 0, http.StatusServiceUnavailable, fmt.Errorf("%w: resolve the pod: %v", errWriteFailed, err)
		}
		workloadUID = root
	}
	serial, err := h.runSerial(ctx, workloadUID, runID)
	if err != nil {
		return "", 0, http.StatusServiceUnavailable, fmt.Errorf("%w: the run's serial: %v", errWriteFailed, err)
	}
	return workloadUID, serial, 0, nil
}

// runSerial is the serial of a run's points: 0 without a run id, else the run's, kept once known. A new
// run takes the next serial after both the database's largest and those assigned here, so two runs
// starting together get two.
func (h *Handler) runSerial(ctx context.Context, workloadUID, runID string) (int, error) {
	if runID == "" {
		return 0, nil
	}
	key := [2]string{workloadUID, runID}
	h.serialsMu.Lock()
	defer h.serialsMu.Unlock()
	if serial, ok := h.serials[key]; ok {
		return serial, nil
	}
	serial, stored, err := h.perfDB.RunSerial(ctx, workloadUID, runID)
	if err != nil {
		return 0, err
	}
	if h.serials == nil || len(h.serials) >= maxRunSerials {
		h.serials, h.next = map[[2]string]int{}, map[string]int{}
	}
	if !stored {
		serial = max(serial, h.next[workloadUID])
	}
	h.next[workloadUID] = max(h.next[workloadUID], serial+1)
	h.serials[key] = serial
	return serial, nil
}

// HandleLogs processes wandb.log() hook payloads.
// Route: POST /api/v1/wandb/logs
//
// The points go under workload_uid or, without one, the root workload of pod_uid or pod_name; a request
// with none is answered 400, and one whose pod is not known 404. A write that fails stops the request,
// answered 503, which a sender may retry: the points merge on their key.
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
	workloadUID, serial, status, err := h.target(r.Context(), req.WorkloadUID, req.PodUID, req.PodName, req.RunID)
	if err != nil {
		h.answerFailed(w, status, err, len(req.Logs))
		return
	}

	stored, failed := 0, 0
	for i := range req.Logs {
		ok, err := h.storeLogs(r.Context(), workloadUID, serial, req.RunID, &req.Logs[i])
		if err != nil {
			klog.V(1).Infof("WandB: store failed: %v", err)
			failed = len(req.Logs) - i
			break
		}
		if ok {
			stored++
		}
	}
	h.answer(w, len(req.Logs), stored, failed)
}

// HandleMetrics processes structured metric payloads.
// Route: POST /api/v1/wandb/metrics
//
// Its points go where HandleLogs puts them, and its failures are answered the same way.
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
	workloadUID, serial, status, err := h.target(r.Context(), req.WorkloadUID, req.PodUID, req.PodName, req.RunID)
	if err != nil {
		h.answerFailed(w, status, err, len(req.Metrics))
		return
	}

	stored, failed := 0, 0
	for i, m := range req.Metrics {
		perf := map[string]any{m.Name: m.Value}
		if req.RunID != "" {
			perf["run_id"] = req.RunID
		}
		rec := &performance.Record{
			WorkloadID:  workloadUID,
			DataSource:  performance.DataSourceWandB,
			Iteration:   int(m.Step),
			Serial:      serial,
			Performance: perf,
		}
		if err := h.perfDB.Upsert(r.Context(), rec); err != nil {
			klog.V(1).Infof("WandB metrics: upsert failed: %v", err)
			failed = len(req.Metrics) - i
			break
		}
		stored++
	}
	h.answer(w, len(req.Metrics), stored, failed)
}

// answer writes a request's counts, with 503 when some of it was not stored.
func (h *Handler) answer(w http.ResponseWriter, received, stored, failed int) {
	h.stored.Add(int64(stored))
	h.failed.Add(int64(failed))
	w.Header().Set("Content-Type", "application/json")
	if failed > 0 {
		w.Header().Set("Retry-After", retryAfterFailedWrite)
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	fmt.Fprintf(w, `{"received":%d,"stored":%d,"failed":%d}`, received, stored, failed)
}

// answerFailed answers a request none of whose points could be placed; those of a failed database count
// as failed.
func (h *Handler) answerFailed(w http.ResponseWriter, status int, err error, received int) {
	if errors.Is(err, errWriteFailed) {
		klog.V(1).Infof("WandB: %v", err)
		h.failed.Add(int64(received))
		w.Header().Set("Retry-After", retryAfterFailedWrite)
	}
	http.Error(w, err.Error(), status)
}

// HandleStats returns handler statistics.
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "received_total: %d\nstored_total: %d\nfailed_total: %d\n",
		h.received.Load(), h.stored.Load(), h.failed.Load())
}

// storeLogs stores one wandb.log() call, and tells whether it held anything to store.
func (h *Handler) storeLogs(ctx context.Context, workloadUID string, serial int, runID string, log *WandBLog) (bool, error) {
	if len(log.Data) == 0 {
		return false, nil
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
		Serial:      serial,
		Performance: perf,
	}

	return true, h.perfDB.Upsert(ctx, rec)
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

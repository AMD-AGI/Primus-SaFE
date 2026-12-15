/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logparser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

var ansiEscape = regexp.MustCompile(`\x1B\[[0-9;]*[a-zA-Z]`)

// LogRequest is the payload sent by telemetry-gateway (enriched Fluent-bit logs).
type LogRequest struct {
	WorkloadUID  string  `json:"workload_uid"`
	WorkloadName string  `json:"workload_name"`
	NodeName     string  `json:"node_name"`
	Message      string  `json:"message"`
	Timestamp    float64 `json:"timestamp"`
}

// BatchLogRequest is a batch of log entries.
type BatchLogRequest struct {
	Logs []LogRequest `json:"logs"`
}

// Handler receives training logs and runs them through the pattern registry.
type Handler struct {
	registry *Registry
	perfDB   *performance.DB
	received atomic.Int64
	matched  atomic.Int64
}

// NewHandler creates a log parser handler.
func NewHandler(registry *Registry, perfDB *performance.DB) *Handler {
	return &Handler{registry: registry, perfDB: perfDB}
}

// HandleLogs processes a batch of training log lines.
// Route: POST /api/v1/logs/training
func (h *Handler) HandleLogs(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), bodyErrorStatus(err))
		return
	}

	var req BatchLogRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	h.received.Add(int64(len(req.Logs)))

	matched := 0
	for _, entry := range req.Logs {
		if h.processLog(r.Context(), &entry) {
			matched++
		}
	}
	h.matched.Add(int64(matched))

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"received":%d,"matched":%d}`, len(req.Logs), matched)
}

// HandleStats returns processing stats.
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "received_total: %d\nmatched_total: %d\n",
		h.received.Load(), h.matched.Load())
}

// ProcessSingle processes a single log entry (called by NFS watcher and tests).
func (h *Handler) ProcessSingle(ctx context.Context, entry *LogRequest) bool {
	h.received.Add(1)
	if matched := h.processLog(ctx, entry); matched {
		h.matched.Add(1)
		return true
	}
	return false
}

func (h *Handler) processLog(ctx context.Context, entry *LogRequest) bool {
	if entry.WorkloadUID == "" || entry.Message == "" {
		return false
	}

	msg := ansiEscape.ReplaceAllString(entry.Message, "")
	msg = strings.TrimSpace(msg)

	if h.registry.IsBlacklisted(msg) {
		return false
	}

	// Check performance pattern
	if m := h.registry.MatchPerformance(msg); m != nil {
		perf := groupsToPerformance(m.Groups)
		if len(perf) == 0 {
			return false
		}

		iteration := extractIteration(m.Groups)
		ts := extractTimestamp(m.Groups)
		if ts.IsZero() {
			ts = floatToTime(entry.Timestamp)
		}
		rec := &performance.Record{
			WorkloadID:  entry.WorkloadUID,
			NodeName:    entry.NodeName,
			DataSource:  performance.DataSourceLog,
			Iteration:   iteration,
			Serial:      1,
			Performance: perf,
			CreatedAt:   ts,
		}

		if err := h.perfDB.Upsert(ctx, rec); err != nil {
			klog.V(1).Infof("LogParser: failed to upsert performance: %v", err)
		} else {
			h.countHit(ctx, m.PatternID)
		}

		klog.V(2).Infof("LogParser: matched performance for workload=%s iter=%d groups=%v",
			entry.WorkloadUID, iteration, m.Groups)
		return true
	}

	// Check training event patterns (start/end training)
	if subtype, m := h.registry.MatchTrainingEvent(msg); m != nil {
		h.recordEvent(ctx, entry, msg, subtype, m)
		return true
	}

	// Check checkpoint event patterns
	if subtype, m := h.registry.MatchCheckpointEvent(msg); m != nil {
		h.recordEvent(ctx, entry, msg, subtype, m)
		return true
	}

	return false
}

// eventTypes maps a pattern's subtype to the value stored in
// training_events.event_type.
var eventTypes = map[string]string{
	"start_training": performance.EventTypeStartTrain,
	"end_training":   performance.EventTypeEndTrain,
	"save":           performance.EventTypeCheckpointSave,
	"load":           performance.EventTypeCheckpointLoad,
}

// hitTimeout bounds a pattern's hit count update, which runs after the request is answered.
const hitTimeout = 5 * time.Second

// countHit increments the pattern's hit count in the background. The update outlives ctx, the
// request's, which ends once the handler returns, and has its own short timeout.
func (h *Handler) countHit(ctx context.Context, patternID int64) {
	hitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hitTimeout)
	go func() {
		defer cancel()
		h.perfDB.IncrementPatternHit(hitCtx, patternID)
	}()
}

func (h *Handler) recordEvent(ctx context.Context, entry *LogRequest, msg, subtype string, m *MatchResult) {
	h.countHit(ctx, m.PatternID)

	// An operator can add a pattern with a subtype of their own; recording it
	// verbatim is more useful than dropping the event for not being one of the
	// four the built-in patterns produce.
	eventType, ok := eventTypes[subtype]
	if !ok {
		if subtype == "" {
			klog.V(1).Infof("LogParser: pattern %d matched with no event subtype, workload=%s",
				m.PatternID, entry.WorkloadUID)
			return
		}
		eventType = subtype
	}

	ts := extractTimestamp(m.Groups)
	if ts.IsZero() {
		ts = floatToTime(entry.Timestamp)
	}

	ev := &performance.Event{
		WorkloadID:  entry.WorkloadUID,
		NodeName:    entry.NodeName,
		EventType:   eventType,
		Details:     m.Groups,
		Fingerprint: performance.EventFingerprint(entry.WorkloadUID, entry.NodeName, eventType, msg),
		CreatedAt:   ts,
	}
	if err := h.perfDB.InsertEvent(ctx, ev); err != nil {
		klog.V(1).Infof("LogParser: failed to insert training event: %v", err)
		return
	}

	klog.V(2).Infof("LogParser: recorded %s for workload=%s details=%v",
		eventType, entry.WorkloadUID, m.Groups)
}

// groupsToPerformance converts named regex groups to a performance map.
// Keys are the group names (e.g., "loss", "lr", "accuracy").
// Reserved keys (iteration, step, epoch, timestamp) are handled separately.
func groupsToPerformance(groups map[string]string) map[string]any {
	perf := make(map[string]any, len(groups))
	for k, v := range groups {
		if k == "iteration" || k == "step" || k == "epoch" || k == "timestamp" {
			continue
		}
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			perf[k] = f
		} else {
			perf[k] = v
		}
	}
	return perf
}

func extractIteration(groups map[string]string) int {
	for _, key := range []string{"iteration", "step", "epoch"} {
		if v, ok := groups[key]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return 0
}

// extractTimestamp tries to parse a timestamp from the regex named group "timestamp".
// Supports: Unix epoch (int/float), ISO 8601, and common datetime formats.
// Returns zero time if no parseable timestamp found.
func extractTimestamp(groups map[string]string) time.Time {
	v, ok := groups["timestamp"]
	if !ok || v == "" {
		return time.Time{}
	}

	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 1e9 {
		sec := int64(f)
		nsec := int64((f - float64(sec)) * 1e9)
		return time.Unix(sec, nsec)
	}

	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.000000",
		"2006-01-02 15:04:05.000",
		"2006-01-02 15:04:05",
		"Jan 02 15:04:05",
		"01/02 15:04:05",
	} {
		if t, err := time.Parse(layout, v); err == nil {
			if t.Year() == 0 {
				t = t.AddDate(time.Now().Year(), 0, 0)
			}
			return t
		}
	}

	return time.Time{}
}

func floatToTime(ts float64) time.Time {
	if ts <= 0 {
		return time.Now()
	}
	sec := int64(ts)
	nsec := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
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

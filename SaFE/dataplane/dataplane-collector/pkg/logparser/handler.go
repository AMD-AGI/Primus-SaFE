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
	failed   atomic.Int64
}

// NewHandler creates a log parser handler.
func NewHandler(registry *Registry, perfDB *performance.DB) *Handler {
	return &Handler{registry: registry, perfDB: perfDB}
}

// retryAfterFailedWrite is the Retry-After, in seconds, of the 503 for a write the database failed.
const retryAfterFailedWrite = "5"

// HandleLogs processes a batch of training log lines.
// Route: POST /api/v1/logs/training
//
// A write that fails stops the batch, and the lines from it on count as failed: the answer is 503, which a
// sender may retry whole, since the points merge on their key and the events carry a fingerprint.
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

	matched, failed := 0, 0
	for i := range req.Logs {
		ok, err := h.processLog(r.Context(), &req.Logs[i])
		if err != nil {
			klog.V(1).Infof("LogParser: %v; %d lines of the batch not stored", err, len(req.Logs)-i)
			failed = len(req.Logs) - i
			break
		}
		if ok {
			matched++
		}
	}
	h.matched.Add(int64(matched))
	h.failed.Add(int64(failed))

	w.Header().Set("Content-Type", "application/json")
	if failed > 0 {
		w.Header().Set("Retry-After", retryAfterFailedWrite)
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	fmt.Fprintf(w, `{"received":%d,"matched":%d,"failed":%d}`, len(req.Logs), matched, failed)
}

// HandleStats returns processing stats.
func (h *Handler) HandleStats(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "received_total: %d\nmatched_total: %d\nfailed_total: %d\n",
		h.received.Load(), h.matched.Load(), h.failed.Load())
}

// processLog tells whether a line matched a pattern, and fails when what it matched was not stored.
func (h *Handler) processLog(ctx context.Context, entry *LogRequest) (bool, error) {
	if entry.WorkloadUID == "" || entry.Message == "" {
		return false, nil
	}

	msg := ansiEscape.ReplaceAllString(entry.Message, "")
	msg = strings.TrimSpace(msg)

	if h.registry.IsBlacklisted(msg) {
		return false, nil
	}

	// Check performance pattern
	if m := h.registry.MatchPerformance(msg); m != nil {
		perf := groupsToPerformance(m.Groups)
		if len(perf) == 0 {
			return false, nil
		}

		iteration := extractIteration(m.Groups)
		rec := &performance.Record{
			WorkloadID:  entry.WorkloadUID,
			NodeName:    entry.NodeName,
			DataSource:  performance.DataSourceLog,
			Iteration:   iteration,
			Serial:      1,
			Performance: perf,
			CreatedAt:   lineTime(m.Groups, entry.Timestamp, time.Now()),
		}

		if err := h.perfDB.Upsert(ctx, rec); err != nil {
			return true, err
		}
		h.registry.CountHit(m.PatternID)

		klog.V(2).Infof("LogParser: matched performance for workload=%s iter=%d groups=%v",
			entry.WorkloadUID, iteration, m.Groups)
		return true, nil
	}

	// Check training event patterns (start/end training)
	if subtype, m := h.registry.MatchTrainingEvent(msg); m != nil {
		return true, h.recordEvent(ctx, entry, msg, subtype, m)
	}

	// Check checkpoint event patterns
	if subtype, m := h.registry.MatchCheckpointEvent(msg); m != nil {
		return true, h.recordEvent(ctx, entry, msg, subtype, m)
	}

	return false, nil
}

// eventTypes maps a pattern's subtype to the value stored in
// training_events.event_type.
var eventTypes = map[string]string{
	"start_training": performance.EventTypeStartTrain,
	"end_training":   performance.EventTypeEndTrain,
	"save":           performance.EventTypeCheckpointSave,
	"load":           performance.EventTypeCheckpointLoad,
}

// recordEvent stores the event a line matched, and counts the pattern's hit when the event is new.
func (h *Handler) recordEvent(ctx context.Context, entry *LogRequest, msg, subtype string, m *MatchResult) error {
	// An operator can add a pattern with a subtype of their own; recording it
	// verbatim is more useful than dropping the event for not being one of the
	// four the built-in patterns produce.
	eventType, ok := eventTypes[subtype]
	if !ok {
		if subtype == "" {
			klog.V(1).Infof("LogParser: pattern %d matched with no event subtype, workload=%s",
				m.PatternID, entry.WorkloadUID)
			return nil
		}
		eventType = subtype
	}

	ts, known := lineTimeKnown(m.Groups, entry.Timestamp, time.Now())
	at := ts
	if !known {
		at = time.Time{}
	}
	ev := &performance.Event{
		WorkloadID:  entry.WorkloadUID,
		NodeName:    entry.NodeName,
		EventType:   eventType,
		Details:     m.Groups,
		Fingerprint: performance.EventFingerprint(entry.WorkloadUID, entry.NodeName, eventType, msg, at),
		CreatedAt:   ts,
	}
	inserted, err := h.perfDB.InsertEvent(ctx, ev)
	if err != nil {
		return err
	}
	if inserted {
		h.registry.CountHit(m.PatternID)
	}

	klog.V(2).Infof("LogParser: recorded %s for workload=%s details=%v",
		eventType, entry.WorkloadUID, m.Groups)
	return nil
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

// lineTime is when a matched line was written, as lineTimeKnown tells it.
func lineTime(groups map[string]string, sent float64, now time.Time) time.Time {
	t, _ := lineTimeKnown(groups, sent, now)
	return t
}

// lineTimeKnown is when a matched line was written: its "timestamp" group when that is an epoch or carries
// a zone; otherwise the time telemetry-gateway sent with it, which fluent-bit took as it read the line;
// otherwise the group read as UTC; otherwise now, which it tells apart as not known.
func lineTimeKnown(groups map[string]string, sent float64, now time.Time) (time.Time, bool) {
	t, zoned := extractTimestamp(groups, now)
	switch {
	case !t.IsZero() && zoned:
		return t, true
	case sent > 0:
		return floatToTime(sent), true
	case !t.IsZero():
		return t, true
	default:
		return now, false
	}
}

// extractTimestamp tries to parse a timestamp from the regex named group "timestamp": a Unix epoch
// (int/float), RFC 3339, or a common datetime layout, which carries no zone and is read as UTC. A layout
// without a year takes the year that puts the time no more than a day after now, so a line of December 31
// read on January 1 stays in December. It tells whether the time is absolute (an epoch or a zone), and
// returns the zero time when there is no parseable timestamp.
func extractTimestamp(groups map[string]string, now time.Time) (time.Time, bool) {
	v, ok := groups["timestamp"]
	if !ok || v == "" {
		return time.Time{}, false
	}

	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 1e9 {
		sec := int64(f)
		nsec := int64((f - float64(sec)) * 1e9)
		return time.Unix(sec, nsec), true
	}

	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.000000",
		"2006-01-02 15:04:05.000",
		"2006-01-02 15:04:05",
		"Jan 02 15:04:05",
		"01/02 15:04:05",
	} {
		if t, err := time.Parse(layout, v); err == nil {
			if t.Year() == 0 {
				t = t.AddDate(now.Year(), 0, 0)
				if t.After(now.Add(24 * time.Hour)) {
					t = t.AddDate(-1, 0, 0)
				}
			}
			return t, false
		}
	}

	return time.Time{}, false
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

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"k8s.io/klog/v2"
)

// LinesPath is where telemetry-gateway posts the container log lines, on the intake listener.
const LinesPath = "/api/v1/logs/lines"

// Line is one container log line as telemetry-gateway attributes it.
type Line struct {
	WorkloadUID   string `json:"workload_uid"`
	NodeName      string `json:"node_name"`
	Namespace     string `json:"namespace"`
	PodName       string `json:"pod_name"`
	ContainerName string `json:"container_name"`
	Message       string `json:"message"`
}

// LineBatch is the body of POST /api/v1/logs/lines.
type LineBatch struct {
	Logs []Line `json:"logs"`
}

// LinesResult is the answer. Rules is the number of container rules: with none, the sender may stop
// sending for a while.
type LinesResult struct {
	Accepted int `json:"accepted"`
	Rules    int `json:"rules"`
}

// maxLastLine bounds the last matching line kept with a count.
const maxLastLine = 1024

type pendingKey struct{ rule, group string }

type pendingGroup struct {
	labels  map[string]string
	count   int
	message string
}

// HandleLines takes a batch of container log lines and counts those matching a container rule.
func (m *Module) HandleLines(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, m.cfg.MaxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return
	}
	var batch LineBatch
	if err := json.Unmarshal(body, &batch); err != nil {
		http.Error(w, fmt.Sprintf("parse error: %v", err), http.StatusBadRequest)
		return
	}
	rules := m.rules.Load().lines
	m.metrics.lines.Add(float64(len(batch.Logs)))
	for i := range batch.Logs {
		m.match(rules, &batch.Logs[i])
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(LinesResult{Accepted: len(batch.Logs), Rules: len(rules)})
}

// lineLabels name what a line is about: the workload on a node, as Robust's engine counted, or the
// container of a pod no workload owns.
func lineLabels(l *Line) map[string]string {
	out := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			out[k] = v
		}
	}
	set("node", l.NodeName)
	if l.WorkloadUID != "" {
		set("workload", l.WorkloadUID)
		return out
	}
	set("namespace", l.Namespace)
	set("pod", l.PodName)
	set("container", l.ContainerName)
	return out
}

func (m *Module) match(rules []*rule, l *Line) {
	var labels map[string]string
	for _, r := range rules {
		if !r.matches(l.Message) {
			continue
		}
		m.metrics.matches.WithLabelValues(r.name).Inc()
		if labels == nil {
			labels = lineLabels(l)
		}
		key := pendingKey{rule: r.name, group: groupKey(labels)}
		m.mu.Lock()
		g := m.pending[key]
		if g == nil {
			if len(m.pending) >= m.cfg.MaxGroups {
				m.mu.Unlock()
				m.metrics.droppedGroups.Inc()
				continue
			}
			g = &pendingGroup{labels: labels}
			m.pending[key] = g
		}
		g.count++
		g.message = l.Message
		m.mu.Unlock()
	}
}

// flushBatch bounds the rows of one INSERT.
const flushBatch = 500

// flush writes the counts held since the last flush, one row per rule and group. Counts that cannot be
// written are lost: a rule then counts fewer matches, which is better than holding them unbounded.
func (m *Module) flush(ctx context.Context) {
	m.mu.Lock()
	pending := m.pending
	m.pending = map[pendingKey]*pendingGroup{}
	m.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	bucket := m.now()
	var (
		values []string
		args   []any
	)
	write := func() {
		if len(values) == 0 {
			return
		}
		_, err := m.db.ExecContext(ctx, `INSERT INTO log_rule_matches (rule_name, group_key, labels, bucket, count, message) VALUES `+
			strings.Join(values, ", "), args...)
		if err != nil {
			m.metrics.flushErrors.Inc()
			klog.Warningf("[logrules] write the counts of %d groups: %v", len(values), err)
		}
		values, args = values[:0], args[:0]
	}
	for key, g := range pending {
		labels, _ := json.Marshal(g.labels)
		n := len(args)
		values = append(values, fmt.Sprintf("($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6))
		args = append(args, key.rule, key.group, labels, bucket, g.count, lastLine(g.message))
		if len(values) == flushBatch {
			write()
		}
	}
	write()
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLastLine {
		return s
	}
	s = s[:maxLastLine]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// evaluateLines sums the counts every replica wrote for the rule within its window, per group, and
// reports the groups at or above the threshold.
func (m *Module) evaluateLines(ctx context.Context, r *rule, now time.Time) error {
	rows, err := m.db.QueryContext(ctx, `SELECT (array_agg(labels ORDER BY bucket DESC))[1], SUM(count),
		       COALESCE((array_agg(message ORDER BY bucket DESC))[1], '')
		FROM log_rule_matches WHERE rule_name = $1 AND bucket > $2
		GROUP BY group_key HAVING SUM(count) >= $3`, r.name, now.Add(-r.window), r.threshold)
	if err != nil {
		return err
	}
	defer rows.Close()
	type group struct {
		labels  map[string]string
		count   int
		message string
	}
	var groups []group
	for rows.Next() {
		var g group
		var labels []byte
		if err := rows.Scan(&labels, &g.count, &g.message); err != nil {
			return err
		}
		if err := json.Unmarshal(labels, &g.labels); err != nil {
			return fmt.Errorf("labels of a count: %v", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, g := range groups {
		workload := g.labels["workload"]
		m.fire(ctx, r, r.alert(g.labels, workload, g.labels["node"], g.count, g.message))
	}
	return nil
}

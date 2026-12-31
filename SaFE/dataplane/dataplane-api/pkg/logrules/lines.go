/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package logrules

import (
	"bytes"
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

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// LinesPath is where telemetry-gateway posts the container log lines, on the intake listener.
const LinesPath = "/api/v1/logs/lines"

// Line is one container log line, or one of the kernel, as telemetry-gateway attributes it.
type Line struct {
	// Kind is kernel for a line of the kernel, and empty for a container's.
	Kind          string `json:"kind"`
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

// LinesResult is the answer. Rules is the number of container and kernel rules: with none, the sender may stop
// sending for a while.
type LinesResult struct {
	Accepted int `json:"accepted"`
	Rules    int `json:"rules"`
}

// maxLastLine bounds the last matching line kept with a count.
const maxLastLine = 1024

// maxLinesPerRequest bounds the lines of one request; telemetry-gateway sends at most 1000.
const maxLinesPerRequest = 2000

var errTooManyLines = fmt.Errorf("more than %d lines in one request", maxLinesPerRequest)

// decodeLines decodes the lines of a batch, {"logs": [...]}, one at a time, and refuses more than
// maxLinesPerRequest before they are held.
func decodeLines(body []byte) ([]Line, error) {
	var batch struct {
		Logs json.RawMessage `json:"logs"`
	}
	if err := json.Unmarshal(body, &batch); err != nil || len(batch.Logs) == 0 {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(batch.Logs))
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("logs is not an array")
	}
	var out []Line
	for dec.More() {
		if len(out) == maxLinesPerRequest {
			return nil, errTooManyLines
		}
		var l Line
		if err := dec.Decode(&l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	_, err = dec.Token()
	return out, err
}

// dropNUL drops the NUL characters of a line, which Postgres refuses in the counts it writes.
func (l *Line) dropNUL() {
	for _, s := range []*string{&l.WorkloadUID, &l.NodeName, &l.Namespace, &l.PodName, &l.ContainerName, &l.Message} {
		if strings.IndexByte(*s, 0) >= 0 {
			*s = strings.ReplaceAll(*s, "\x00", "")
		}
	}
}

type pendingKey struct{ rule, group string }

type pendingGroup struct {
	labels  map[string]string
	count   int
	message string
}

// HandleLines takes a batch of log lines and counts those matching a rule of their kind.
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
	lines, err := decodeLines(body)
	body = nil
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTooManyLines) {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, fmt.Sprintf("parse error: %v", err), status)
		return
	}
	rules := m.rules.Load().lines
	m.metrics.lines.Add(float64(len(lines)))
	for i := range lines {
		lines[i].dropNUL()
		m.match(rules, &lines[i])
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(LinesResult{Accepted: len(lines), Rules: len(rules)})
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
	lower := ""
	source := amdv1.LogRuleContainer
	if l.Kind == string(amdv1.LogRuleKernel) {
		source = amdv1.LogRuleKernel
	}
	for _, r := range rules {
		if r.source != source {
			continue
		}
		if r.regex == nil && lower == "" {
			lower = strings.ToLower(l.Message)
		}
		if !r.matches(l.Message, lower) {
			continue
		}
		m.metrics.matches.WithLabelValues(r.name).Inc()
		if labels == nil {
			labels = lineLabels(l)
		}
		key := pendingKey{rule: r.id, group: groupKey(labels)}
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
		// Only what the flush writes is kept, copied off the request's line.
		g.message = strings.Clone(lastLine(l.Message))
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
// reports the groups at or above the threshold. The sums come first, from the counts alone; the labels
// and the last line are read for those groups only, from their newest row.
func (m *Module) evaluateLines(ctx context.Context, r *rule, now time.Time) error {
	rows, err := m.db.QueryContext(ctx, `WITH sums AS (
		    SELECT group_key, SUM(count) AS n FROM log_rule_matches
		    WHERE rule_name = $1 AND bucket > $2 GROUP BY group_key HAVING SUM(count) >= $3)
		SELECT DISTINCT ON (m.group_key) m.labels, s.n, COALESCE(m.message, '')
		FROM sums s JOIN log_rule_matches m ON m.rule_name = $1 AND m.group_key = s.group_key AND m.bucket > $2
		ORDER BY m.group_key, m.bucket DESC`, r.id, now.Add(-r.window), r.threshold)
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

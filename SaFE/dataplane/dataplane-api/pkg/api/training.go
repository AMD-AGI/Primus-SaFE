/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Page sizes of GET /workloads/{uid}/training/points.
const (
	DefaultTrainingPoints = 1000
	MaxTrainingPoints     = 5000
)

// MaxTrainingMetricNames bounds the metric names GET /workloads/{uid}/training/metrics lists, over
// all sources.
const MaxTrainingMetricNames = 5000

// TrainingMetrics is the body of GET /workloads/{uid}/training/metrics: what training-analyzer
// recorded for the workload, per data source.
type TrainingMetrics struct {
	WorkloadUID string           `json:"workload_uid"`
	Sources     []TrainingSource `json:"sources"`
	Truncated   bool             `json:"truncated,omitempty"`
	Meta
}

// TrainingSource is one data source of a workload's training points: log, wandb, tensorflow or
// inference. Metrics are the names that have a number in at least one of its points.
type TrainingSource struct {
	Source          string   `json:"source"`
	Points          int64    `json:"points"`
	FirstIteration  int      `json:"first_iteration"`
	LastIteration   int      `json:"last_iteration"`
	FirstRecordedAt string   `json:"first_recorded_at"`
	LastRecordedAt  string   `json:"last_recorded_at"`
	Metrics         []string `json:"metrics"`
}

// TrainingPoints is one page of GET /workloads/{uid}/training/points.
type TrainingPoints struct {
	WorkloadUID string          `json:"workload_uid"`
	Items       []TrainingPoint `json:"items"`
	Continue    string          `json:"continue"`
	Meta
}

// TrainingPoint is what one data source recorded for one iteration of one run (serial) of the
// workload: the numeric metrics, the node and when it was first recorded.
type TrainingPoint struct {
	Source     string             `json:"source"`
	Serial     int                `json:"serial"`
	Iteration  int                `json:"iteration"`
	Node       string             `json:"node,omitempty"`
	RecordedAt string             `json:"recorded_at"`
	Metrics    map[string]float64 `json:"metrics"`
}

const trainingSourcesQuery = `SELECT data_source, COUNT(*), MIN(iteration), MAX(iteration), MIN(created_at), MAX(created_at)
FROM training_performance
WHERE workload_id = ANY($1)
GROUP BY data_source
ORDER BY data_source`

const trainingMetricNamesQuery = `SELECT DISTINCT tp.data_source, e.key
FROM training_performance tp,
     jsonb_each(CASE WHEN jsonb_typeof(tp.performance) = 'object' THEN tp.performance ELSE '{}'::jsonb END) AS e
WHERE tp.workload_id = ANY($1) AND jsonb_typeof(e.value) = 'number'
ORDER BY 1, 2
LIMIT $2`

// workloadRootQuery is the root of a workload row: the workload it was dispatched for, itself for a
// root.
const workloadRootQuery = `SELECT COALESCE(NULLIF(root_uid, ''), uid) FROM workload WHERE uid = $1`

// trainingUIDs are the workload ids a workload's training points are stored under: its own uid,
// its SaFE uid, which telemetry-gateway puts on the log lines it forwards to the collector, and its
// root, under which the collector's inference scraper stores; each once.
func trainingUIDs(ctx context.Context, db *sql.DB, wl *Workload) ([]string, error) {
	uids := []string{wl.UID}
	add := func(uid string) {
		if uid != "" && !slices.Contains(uids, uid) {
			uids = append(uids, uid)
		}
	}
	add(wl.SafeUID)
	var root string
	switch err := db.QueryRowContext(ctx, workloadRootQuery, wl.UID).Scan(&root); {
	case err == nil:
		add(root)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	return uids, nil
}

func (a *API) handleTrainingMetrics(w http.ResponseWriter, r *http.Request) {
	withNames := true
	switch v := r.URL.Query().Get("names"); v {
	case "", "true":
	case "false":
		withNames = false
	default:
		a.writeError(w, r, invalidArgument("names %q is not true or false", v))
		return
	}
	wl, err := a.resolveWorkload(r.Context(), r.PathValue("uid"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	resp := &TrainingMetrics{WorkloadUID: wl.UID, Sources: []TrainingSource{}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		resp.Sources = resp.Sources[:0]
		resp.Truncated = false
		uids, err := trainingUIDs(ctx, db, wl)
		if err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, trainingSourcesQuery, pq.Array(uids))
		if err != nil {
			return err
		}
		defer rows.Close()
		bySource := map[string]int{}
		for rows.Next() {
			var s TrainingSource
			var first, last time.Time
			if err := rows.Scan(&s.Source, &s.Points, &s.FirstIteration, &s.LastIteration, &first, &last); err != nil {
				return err
			}
			s.FirstRecordedAt, s.LastRecordedAt, s.Metrics = formatTime(first), formatTime(last), []string{}
			bySource[s.Source] = len(resp.Sources)
			resp.Sources = append(resp.Sources, s)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(resp.Sources) == 0 || !withNames {
			return nil
		}
		names, err := db.QueryContext(ctx, trainingMetricNamesQuery, pq.Array(uids), MaxTrainingMetricNames+1)
		if err != nil {
			return err
		}
		defer names.Close()
		n := 0
		for names.Next() {
			var source, name string
			if err := names.Scan(&source, &name); err != nil {
				return err
			}
			if n++; n > MaxTrainingMetricNames {
				resp.Truncated = true
				break
			}
			if i, ok := bySource[source]; ok {
				resp.Sources[i].Metrics = append(resp.Sources[i].Metrics, name)
			}
		}
		return names.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// trainingCursor is the position after the last point of a page, and the order it was read in.
type trainingCursor struct {
	Iteration int   `json:"i"`
	ID        int64 `json:"id"`
	Desc      bool  `json:"d,omitempty"`
}

func (c trainingCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func parseTrainingCursor(s string) (*trainingCursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	var c trainingCursor
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c.ID <= 0 {
		return nil, invalidArgument("continue is not a token this server returned")
	}
	return &c, nil
}

func (a *API) handleTrainingPoints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := DefaultTrainingPoints
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			a.writeError(w, r, invalidArgument("limit %q is not a positive integer", s))
			return
		}
		limit = min(n, MaxTrainingPoints)
	}
	desc := false
	switch order := q.Get("order"); order {
	case "", "asc":
	case "desc":
		desc = true
	default:
		a.writeError(w, r, invalidArgument("order %q is not asc or desc", order))
		return
	}
	cur, err := parseTrainingCursor(q.Get("continue"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if cur != nil && cur.Desc != desc {
		a.writeError(w, r, invalidArgument("continue was returned for the other order"))
		return
	}
	var metrics []string
	for _, m := range strings.Split(q.Get("metrics"), ",") {
		if m = strings.TrimSpace(m); m != "" {
			metrics = append(metrics, m)
		}
	}
	wl, err := a.resolveWorkload(r.Context(), r.PathValue("uid"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	source := q.Get("source")
	query := trainingPointsQuery(source != "", len(metrics) > 0, cur != nil, desc)
	args := []any{nil}
	if source != "" {
		args = append(args, source)
	}
	if len(metrics) > 0 {
		args = append(args, pq.Array(metrics))
	}
	if cur != nil {
		args = append(args, cur.Iteration, cur.ID)
	}
	args = append(args, limit+1)

	resp := &TrainingPoints{WorkloadUID: wl.UID, Items: []TrainingPoint{}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		resp.Items, resp.Continue = resp.Items[:0], ""
		uids, err := trainingUIDs(ctx, db, wl)
		if err != nil {
			return err
		}
		args[0] = pq.Array(uids)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last trainingCursor
		for rows.Next() {
			var (
				p           TrainingPoint
				id          int64
				recordedAt  time.Time
				performance []byte
			)
			if err := rows.Scan(&id, &p.Source, &p.Serial, &p.Iteration, &p.Node, &recordedAt, &performance); err != nil {
				return err
			}
			if len(resp.Items) == limit {
				resp.Continue = last.encode()
				break
			}
			p.RecordedAt, p.Metrics = formatTime(recordedAt), numericMetrics(performance)
			if len(metrics) > 0 {
				for name := range p.Metrics {
					if !slices.Contains(metrics, name) {
						delete(p.Metrics, name)
					}
				}
			}
			resp.Items = append(resp.Items, p)
			last = trainingCursor{Iteration: p.Iteration, ID: id, Desc: desc}
		}
		return rows.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// trainingPointsQuery is the page query of /training/points: $1 the workload's uids, then the
// source, the metric names, the cursor and the limit, as many as are used. Each uid is read on its
// own, so its rows come from the (workload_id, iteration, id) index in order up to the limit, and
// only those few are merged; one query over all the uids would sort every point of the workload.
// The metric filter is `?|` alone, which the planner estimates from the column's statistics: a
// jsonb_typeof condition next to it, estimated at the default 0.5%, made a common metric look rare
// enough that the plan read every row of the uid and sorted them. The writers store objects, and
// numericMetrics reads nothing from another value.
func trainingPointsQuery(source, metrics, cursor, desc bool) string {
	n := 1
	next := func() string { n++; return "$" + strconv.Itoa(n) }
	cmp, dir := ">", ""
	if desc {
		cmp, dir = "<", " DESC"
	}
	inner := `SELECT id, data_source, serial, iteration, COALESCE(node_name, '') AS node_name, created_at, performance
    FROM training_performance
    WHERE workload_id = u.uid`
	if source {
		inner += " AND lower(data_source) = lower(" + next() + ")"
	}
	if metrics {
		inner += " AND performance ?| " + next() + "::text[]"
	}
	if cursor {
		i, id := next(), next()
		inner += " AND (iteration, id) " + cmp + " (" + i + ", " + id + ")"
	}
	limit := next()
	inner += " ORDER BY iteration" + dir + ", id" + dir + " LIMIT " + limit
	return `SELECT t.id, t.data_source, t.serial, t.iteration, t.node_name, t.created_at, t.performance
FROM unnest($1::text[]) AS u(uid)
CROSS JOIN LATERAL (` + inner + `) t
ORDER BY t.iteration` + dir + `, t.id` + dir + ` LIMIT ` + limit
}

// numericMetrics returns the entries of a performance object whose values are numbers; others,
// such as the file a TensorBoard point came from, are left out.
func numericMetrics(performance []byte) map[string]float64 {
	out := map[string]float64{}
	dec := json.NewDecoder(bytes.NewReader(performance))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return out
	}
	for k, v := range m {
		if n, ok := v.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				out[k] = f
			}
		}
	}
	return out
}

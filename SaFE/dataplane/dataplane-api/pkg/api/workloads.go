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
	"strings"
	"time"
)

// Labels SaFE puts on the objects it dispatches, which the workload table keeps in labels.
const (
	LabelWorkloadID   = "primus-safe.workload.id"
	LabelWorkloadUID  = "primus-safe.workload.uid"
	LabelWorkloadKind = "primus-safe.workload.kind"
	LabelWorkspaceID  = "primus-safe.workspace.id"
)

// originSaFE marks the rows SaFE pushed for its own Workload objects (kind 'Workload'): there uid is
// the SaFE uid, name the SaFE id and namespace the workspace.
const originSaFE = "primus-safe"

// Column expressions of the workload table (alias w). A filter on a value the row does not carry
// matches nothing, so workspace and kind filters narrow only rows that have them.
var (
	exprID        = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' THEN w.name END, '')`
	exprSafeUID   = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadUID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' THEN w.uid END, '')`
	exprWorkspace = `COALESCE(NULLIF(w.labels->>'` + LabelWorkspaceID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' THEN w.namespace END, '')`
	exprKind      = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadKind + `', ''), w.kind, '')`
	exprFinished  = `COALESCE(w.end_at, w.deleted_at)`
)

var workloadColumns = strings.Join([]string{
	exprID, exprSafeUID, "w.uid", "COALESCE(w.name, '')", "COALESCE(w.namespace, '')", exprWorkspace, exprKind,
	"w.infra_type", "w.phase", "w.gpu_request", "COALESCE(w.parent_uid, '')", "w.origin",
	"w.created_at", "w.updated_at", "w.end_at", "w.deleted_at",
}, ", ")

// Workload is one row of the workload table. ID and SafeUID are empty for a workload SaFE did not
// dispatch; UID is the uid of the object in this cluster, or the SaFE uid for the row SaFE pushed.
type Workload struct {
	ID         string  `json:"id"`
	SafeUID    string  `json:"safe_uid"`
	UID        string  `json:"uid"`
	Name       string  `json:"name"`
	Namespace  string  `json:"namespace"`
	Workspace  string  `json:"workspace"`
	Kind       string  `json:"kind"`
	InfraType  string  `json:"infra_type"`
	Phase      string  `json:"phase"`
	GPURequest int     `json:"gpu_request"`
	ParentUID  string  `json:"parent_uid"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
	FinishedAt *string `json:"finished_at,omitempty"`
	DeletedAt  *string `json:"deleted_at,omitempty"`

	origin    string
	createdAt time.Time
}

func scanWorkload(rows *sql.Rows) (Workload, error) {
	var (
		w                 Workload
		created, updated  time.Time
		finished, deleted sql.NullTime
	)
	err := rows.Scan(&w.ID, &w.SafeUID, &w.UID, &w.Name, &w.Namespace, &w.Workspace, &w.Kind,
		&w.InfraType, &w.Phase, &w.GPURequest, &w.ParentUID, &w.origin,
		&created, &updated, &finished, &deleted)
	if err != nil {
		return w, err
	}
	w.createdAt = created
	w.CreatedAt, w.UpdatedAt = formatTime(created), formatTime(updated)
	w.FinishedAt, w.DeletedAt = nullTime(finished), nullTime(deleted)
	return w, nil
}

func nullTime(t sql.NullTime) *string {
	if !t.Valid {
		return nil
	}
	return formatTimePtr(&t.Time)
}

// WorkloadList is the body of GET /workloads. Continue is empty on the last page.
type WorkloadList struct {
	Items    []Workload `json:"items"`
	Total    int        `json:"total"`
	Continue string     `json:"continue"`
	Meta
}

// where collects the conditions and arguments of a query.
type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, args ...any) {
	for _, arg := range args {
		w.args = append(w.args, arg)
		cond = strings.Replace(cond, "?", fmt.Sprintf("$%d", len(w.args)), 1)
	}
	w.conds = append(w.conds, cond)
}

func (w *where) eq(expr string, value string) {
	if value != "" {
		w.add(expr+" = ?", value)
	}
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func (a *API) handleListWorkloads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parseLimit(q)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	start, end, err := parseRange(q)
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	after, err := parseCursor(q)
	if err != nil {
		a.writeError(w, r, err)
		return
	}

	var f where
	f.eq(exprID, q.Get("id"))
	f.eq("w.name", q.Get("name"))
	f.eq("w.namespace", q.Get("namespace"))
	f.eq(exprWorkspace, q.Get("workspace"))
	f.eq(exprKind, q.Get("kind"))
	f.eq("w.phase", q.Get("phase"))
	// Runs overlapping [start, end]: created by end, and not finished before start.
	if !end.IsZero() {
		f.add("w.created_at <= ?", end)
	}
	if !start.IsZero() {
		f.add("("+exprFinished+" IS NULL OR "+exprFinished+" >= ?)", start)
	}
	count := "SELECT COUNT(*) FROM workload w" + f.sql()
	countArgs := append([]any(nil), f.args...)
	if after != nil {
		f.add("(w.created_at < ? OR (w.created_at = ? AND w.uid > ?))", after.T, after.T, after.ID)
	}
	list := "SELECT " + workloadColumns + " FROM workload w" + f.sql() +
		fmt.Sprintf(" ORDER BY w.created_at DESC, w.uid ASC LIMIT %d", limit+1)

	resp := &WorkloadList{Items: []Workload{}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, count, countArgs...).Scan(&resp.Total); err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, list, f.args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanWorkload(rows)
			if err != nil {
				return err
			}
			resp.Items = append(resp.Items, item)
		}
		return rows.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if len(resp.Items) > limit {
		resp.Items = resp.Items[:limit]
		last := resp.Items[limit-1]
		resp.Continue = cursor{T: last.createdAt, ID: last.UID}.encode()
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// maxWorkloadCandidates bounds the rows one key may resolve to: a SaFE workload has its own row
// and one per object it was dispatched as.
const maxWorkloadCandidates = 50

// resolveWorkload finds the workload a key names: the SaFE id, the SaFE uid or the uid of the
// object in this cluster.
func (a *API) resolveWorkload(ctx context.Context, key string) (*Workload, error) {
	query := "SELECT " + workloadColumns + " FROM workload w WHERE w.uid = $1 OR " +
		"w.labels->>'" + LabelWorkloadUID + "' = $1 OR w.labels->>'" + LabelWorkloadID + "' = $1 OR " +
		"(w.origin = '" + originSaFE + "' AND w.name = $1) " +
		fmt.Sprintf("ORDER BY w.created_at DESC, w.uid ASC LIMIT %d", maxWorkloadCandidates)
	var candidates []Workload
	err := a.stores.Postgres.Do(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query, key)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanWorkload(rows)
			if err != nil {
				return err
			}
			candidates = append(candidates, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if w := pickWorkload(key, candidates); w != nil {
		return w, nil
	}
	return nil, notFound("no workload has the id, SaFE uid or uid %q", key)
}

// pickWorkload chooses among the rows a key matched, newest first: the cluster object whose uid
// the key is; else the newest cluster object the key names by SaFE id or uid, so a SaFE uid
// resolves to what runs in this cluster; else the row SaFE pushed.
func pickWorkload(key string, candidates []Workload) *Workload {
	rank := func(w *Workload) int {
		switch {
		case w.origin != originSaFE && w.UID == key:
			return 0
		case w.origin != originSaFE && (w.ID == key || w.SafeUID == key):
			return 1
		case w.UID == key || w.ID == key || w.SafeUID == key:
			return 2
		}
		return -1
	}
	var best *Workload
	bestRank := -1
	for i := range candidates {
		c := &candidates[i]
		r := rank(c)
		if r < 0 {
			continue
		}
		if best == nil || r < bestRank || (r == bestRank && c.createdAt.After(best.createdAt)) {
			best, bestRank = c, r
		}
	}
	return best
}

// WorkloadResponse is the body of GET /workloads/{uid}.
type WorkloadResponse struct {
	Workload
	Meta
}

func (a *API) handleGetWorkload(w http.ResponseWriter, r *http.Request) {
	wl, err := a.resolveWorkload(r.Context(), r.PathValue("uid"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, &WorkloadResponse{Workload: *wl})
}

// Instance is one row of workload_instances: a pod on Kubernetes.
type Instance struct {
	PodUID     string  `json:"pod_uid"`
	Name       string  `json:"name"`
	Namespace  string  `json:"namespace"`
	Node       string  `json:"node"`
	IP         string  `json:"ip"`
	Phase      string  `json:"phase"`
	Image      string  `json:"image"`
	ExitCode   *int    `json:"exit_code,omitempty"`
	CreatedAt  *string `json:"created_at,omitempty"`
	StartedAt  *string `json:"started_at,omitempty"`
	FinishedAt *string `json:"finished_at,omitempty"`
	UpdatedAt  *string `json:"updated_at,omitempty"`
}

// InstanceList is the body of GET /workloads/{uid}/instances. Truncated says there were more than
// MaxInstances, of which the oldest are listed.
type InstanceList struct {
	WorkloadUID string     `json:"workload_uid"`
	Items       []Instance `json:"items"`
	Truncated   bool       `json:"truncated,omitempty"`
	Meta
}

// MaxInstances bounds the instances listed for one workload.
const MaxInstances = 5000

const instancesQuery = `SELECT wi.instance_id, wi.name, COALESCE(wi.namespace, ''), COALESCE(wi.nodes, ''),
       COALESCE(wi.ip, ''), wi.state, COALESCE(wi.image, ''), wi.exit_code,
       wi.created_at, wi.start_time, wi.end_time, wi.updated_at
FROM workload_instance_reference r
JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
WHERE r.workload_uid = $1
ORDER BY wi.created_at ASC NULLS LAST, wi.instance_id ASC
LIMIT $2`

func (a *API) handleWorkloadInstances(w http.ResponseWriter, r *http.Request) {
	wl, err := a.resolveWorkload(r.Context(), r.PathValue("uid"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	resp := &InstanceList{WorkloadUID: wl.UID, Items: []Instance{}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, instancesQuery, wl.UID, MaxInstances+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				in                                  Instance
				exit                                sql.NullInt64
				created, started, finished, updated sql.NullTime
			)
			if err := rows.Scan(&in.PodUID, &in.Name, &in.Namespace, &in.Node, &in.IP, &in.Phase, &in.Image,
				&exit, &created, &started, &finished, &updated); err != nil {
				return err
			}
			if exit.Valid {
				code := int(exit.Int64)
				in.ExitCode = &code
			}
			in.CreatedAt, in.StartedAt = nullTime(created), nullTime(started)
			in.FinishedAt, in.UpdatedAt = nullTime(finished), nullTime(updated)
			resp.Items = append(resp.Items, in)
		}
		return rows.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if len(resp.Items) > MaxInstances {
		resp.Items, resp.Truncated = resp.Items[:MaxInstances], true
	}
	a.writeJSON(w, http.StatusOK, resp)
}

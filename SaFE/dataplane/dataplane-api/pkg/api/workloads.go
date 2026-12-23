/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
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

// derivedLateral derives the phase and the end of a workload row (alias w) from its instances, as
// d.phase and d.finished_at, for a row that does not store them. The rule, first match wins:
//
//   - no instance: neither;
//   - Running: an instance is RUNNING and has not ended;
//   - Failed: every instance has ended and one is FAILED, CANCELLED or TIMEOUT;
//   - Succeeded: every instance is COMPLETED;
//   - Pending: otherwise.
//
// An instance has ended when it has an end_time or a terminal state (COMPLETED, FAILED, CANCELLED,
// TIMEOUT). d.finished_at is the latest end_time once every instance has ended.
const derivedLateral = ` LEFT JOIN LATERAL (
	SELECT CASE
	         WHEN COUNT(*) = 0 THEN NULL
	         WHEN BOOL_OR(i.state = 'RUNNING' AND NOT i.ended) THEN 'Running'
	         WHEN BOOL_AND(i.ended) AND BOOL_OR(i.state IN ('FAILED', 'CANCELLED', 'TIMEOUT')) THEN 'Failed'
	         WHEN BOOL_AND(i.state = 'COMPLETED') THEN 'Succeeded'
	         ELSE 'Pending'
	       END AS phase,
	       CASE WHEN BOOL_AND(i.ended) THEN MAX(i.end_time) END AS finished_at
	FROM (
		SELECT wi.state, wi.end_time,
		       wi.end_time IS NOT NULL OR wi.state IN ('COMPLETED', 'FAILED', 'CANCELLED', 'TIMEOUT') AS ended
		FROM workload_instance_reference r
		JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE r.workload_uid = w.uid
	) i
) d ON TRUE`

// gpusLateral derives the GPUs a workload row (alias w) asked for from its instances, as g.gpus, for
// a row that stores none: only SaFE's workload push stores gpu_request, and a cluster read through
// its data plane gets no push. An instance's gpu_allocated is what its pod's spec requests, so the
// sum over the instances there at one time is the workload's request; the most at one time is
// taken, so a pod created again after a restart, or a job run again, is not added to the one it
// replaced. A SUPERSEDED instance, an earlier run of a Slurm or Spur job, is left out for the same
// reason, as it may have no end. An instance counts from its creation, not its start, which is the
// node's clock and may be behind the end of the pod it replaced, to its end, and for at least an
// instant, as rows Robust wrote may end before they were created.
const gpusLateral = ` LEFT JOIN LATERAL (
	SELECT MAX(t.held) AS gpus
	FROM (
		SELECT SUM(e.gpus) OVER (ORDER BY e.at, e.gpus) AS held
		FROM (
			SELECT wi.gpu_allocated AS gpus, COALESCE(wi.created_at, wi.start_time) AS begun,
			       CASE WHEN wi.end_time IS NOT NULL OR wi.state IN ('COMPLETED', 'FAILED', 'CANCELLED', 'TIMEOUT')
			            THEN COALESCE(wi.end_time, wi.updated_at) END AS ended
			FROM workload_instance_reference r
			JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
			WHERE w.gpu_request = 0 AND r.workload_uid = w.uid AND wi.gpu_allocated > 0
			  AND wi.state <> 'SUPERSEDED' AND COALESCE(wi.created_at, wi.start_time) IS NOT NULL
		) i
		CROSS JOIN LATERAL (VALUES
			(i.begun, i.gpus),
			(CASE WHEN i.ended IS NOT NULL THEN GREATEST(i.ended, i.begun + INTERVAL '1 microsecond') END, -i.gpus)
		) e(at, gpus)
		WHERE e.at IS NOT NULL
	) t
) g ON TRUE`

// deletedLateral derives when a workload row (alias w) was deleted from its instances, as
// x.deleted_at, for a row that stores none: only SaFE's workload push stores it, as with gpu_request.
//
// It is derived only for an object SaFE dispatched that keeps its pods as long as it is there: a
// PyTorchJob, Job or Sandbox with a parent. The row of the SaFE Workload itself, which has no parent
// or the origin primus-safe, gets none: SaFE may dispatch it again hours after its pods were deleted.
// Nor does an object that may outlive its pods, such as a Deployment scaled to zero, the ReplicaSet
// of an earlier rollout or a RayJob whose cluster was shut down.
//
// The pods of such an object are deleted with it, so it was deleted when the last of them was, once
// every one has ended and been deleted. A pod with neither pod_status nor containers was gone before
// telemetry-gateway first listed the cluster's pods: it writes the containers of every pod it sees.
// Two limits: while a job replaces its only pod, it reads as deleted until the new pod is recorded;
// and one deleted while telemetry-gateway was down never does, as a pod that went away unseen is
// closed without a deletion. pod_status and containers are read off the row as JSON, so a database
// without the columns (storeSchema) reads none.
const deletedLateral = ` LEFT JOIN LATERAL (
	SELECT CASE WHEN BOOL_AND(i.ended AND (i.unseen OR i.requested_at IS NOT NULL)) THEN MAX(i.requested_at) END AS deleted_at
	FROM (
		SELECT (p.pod->'pod_status'->'deletion'->>'requested_at')::timestamptz AS requested_at,
		       COALESCE(p.pod->>'pod_status', p.pod->>'containers') IS NULL AS unseen,
		       wi.end_time IS NOT NULL OR wi.state IN ('COMPLETED', 'FAILED', 'CANCELLED', 'TIMEOUT') AS ended
		FROM workload_instance_reference r
		JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		CROSS JOIN LATERAL (SELECT to_jsonb(wi) AS pod) p
		WHERE w.deleted_at IS NULL AND w.kind IN ('PyTorchJob', 'Job', 'Sandbox')
		  AND COALESCE(w.parent_uid, '') <> '' AND COALESCE(w.origin, '') <> '` + originSaFE + `'
		  AND r.workload_uid = w.uid
	) i
) x ON TRUE`

// Column expressions of the workload table (alias w, with derivedLateral as d). A filter on a
// value the row does not carry matches nothing, so workspace and kind filters narrow only rows that
// have them. The dispatcher labels a workload's Pods with the workspace but not every object it
// creates, so a row of a workload SaFE dispatched falls back to its namespace, which is named after
// the workspace, as telemetry-gateway does for the workspace label. The phase and the end are the
// stored ones; derived ones (derivedLateral) only stand in for a row that has none, and an end is
// derived only while the stored phase is empty or one that ends a workload (Succeeded, Failed,
// Stopped), so a row SaFE reports running is never ended.
var (
	exprID        = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' THEN w.name END, '')`
	exprSafeUID   = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadUID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' THEN w.uid END, '')`
	exprWorkspace = `COALESCE(NULLIF(w.labels->>'` + LabelWorkspaceID + `', ''), CASE WHEN w.origin = '` + originSaFE + `' OR w.labels->>'` + LabelWorkloadID + `' <> '' THEN w.namespace END, '')`
	exprKind      = `COALESCE(NULLIF(w.labels->>'` + LabelWorkloadKind + `', ''), w.kind, '')`
	exprPhase     = `COALESCE(NULLIF(w.phase, ''), d.phase, '')`
	exprEnd       = `COALESCE(w.end_at, CASE WHEN w.phase IN ('', 'Succeeded', 'Failed', 'Stopped') THEN d.finished_at END)`
	exprFinished  = `COALESCE(` + exprEnd + `, w.deleted_at)`

	// exprGPURequest needs gpusLateral as g, and exprDeleted deletedLateral as x.
	exprGPURequest = `COALESCE(NULLIF(w.gpu_request, 0), g.gpus, 0)`
	exprDeleted    = `COALESCE(w.deleted_at, x.deleted_at)`
)

var workloadColumns = strings.Join([]string{
	exprID, exprSafeUID, "w.uid", "COALESCE(w.name, '')", "COALESCE(w.namespace, '')", exprWorkspace, exprKind,
	"COALESCE(w.user_name, '')", "w.infra_type", exprPhase, exprGPURequest, "COALESCE(w.parent_uid, '')", "w.origin",
	"w.created_at", "w.updated_at", exprEnd, exprDeleted,
}, ", ")

// selectWorkloads reads the rows inner selects, newest first, with their phase, end, GPU request and
// deletion derived where they store none. inner selects w.* from the workload table, ordered and limited, so
// these are derived for the rows returned only.
func selectWorkloads(inner string) string {
	return "SELECT " + workloadColumns + " FROM (" + inner + ") w" + derivedLateral + gpusLateral + deletedLateral + " ORDER BY w.created_at DESC, w.uid ASC"
}

// Workload is one row of the workload table. ID and SafeUID are empty for a workload SaFE did not
// dispatch; UID is the uid of the object in this cluster, or the SaFE uid for the row SaFE pushed.
// Phase and FinishedAt are the stored ones, else derived from the instances (derivedLateral), and so
// are GPURequest (gpusLateral) and DeletedAt (deletedLateral).
// Stop is the earliest stop event a user or SaFE stopped one of its instances with, null without
// one (see fillWorkloadStops); SaFE's apiserver fills a null one from the Workload's own record.
type Workload struct {
	ID         string  `json:"id"`
	SafeUID    string  `json:"safe_uid"`
	UID        string  `json:"uid"`
	Name       string  `json:"name"`
	Namespace  string  `json:"namespace"`
	Workspace  string  `json:"workspace"`
	Kind       string  `json:"kind"`
	User       string  `json:"user"`
	InfraType  string  `json:"infra_type"`
	Phase      string  `json:"phase"`
	GPURequest int     `json:"gpu_request"`
	ParentUID  string  `json:"parent_uid"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
	FinishedAt *string `json:"finished_at,omitempty"`
	DeletedAt  *string `json:"deleted_at,omitempty"`
	Stop       *Stop   `json:"stop"`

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
		&w.User, &w.InfraType, &w.Phase, &w.GPURequest, &w.ParentUID, &w.origin,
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
	f.eq(exprPhase, q.Get("phase"))
	// Runs overlapping [start, end]: created by end, and not finished before start.
	if !end.IsZero() {
		f.add("w.created_at <= ?", end)
	}
	if !start.IsZero() {
		f.add("("+exprFinished+" IS NULL OR "+exprFinished+" >= ?)", start)
	}
	// The phase and start filters read the derived phase and end, so only they derive them for
	// every row they look at.
	from := " FROM workload w"
	if q.Get("phase") != "" || !start.IsZero() {
		from += derivedLateral
	}
	count := "SELECT COUNT(*)" + from + f.sql()
	countArgs := append([]any(nil), f.args...)
	if after != nil {
		f.add("(w.created_at < ? OR (w.created_at = ? AND w.uid > ?))", after.T, after.T, after.ID)
	}
	list := selectWorkloads("SELECT w.*" + from + f.sql() +
		fmt.Sprintf(" ORDER BY w.created_at DESC, w.uid ASC LIMIT %d", limit+1))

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
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		return a.fillWorkloadStops(ctx, db, resp.Items[:min(len(resp.Items), limit)])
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
	query := selectWorkloads("SELECT w.* FROM workload w WHERE w.uid = $1 OR " +
		"w.labels->>'" + LabelWorkloadUID + "' = $1 OR w.labels->>'" + LabelWorkloadID + "' = $1 OR " +
		"(w.origin = '" + originSaFE + "' AND w.name = $1) " +
		fmt.Sprintf("ORDER BY w.created_at DESC, w.uid ASC LIMIT %d", maxWorkloadCandidates))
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
	items := []Workload{*wl}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		return a.fillWorkloadStops(ctx, db, items)
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, &WorkloadResponse{Workload: items[0]})
}

// Instance is one row of workload_instances: a pod on Kubernetes. Containers is left out until the
// pod's containers are recorded. Stop is what stopped the pod (see Stop), null when nothing did.
type Instance struct {
	PodUID         string      `json:"pod_uid"`
	Name           string      `json:"name"`
	Namespace      string      `json:"namespace"`
	Node           string      `json:"node"`
	IP             string      `json:"ip"`
	Phase          string      `json:"phase"`
	Image          string      `json:"image"`
	ExitCode       *int        `json:"exit_code,omitempty"`
	Reason         string      `json:"reason,omitempty"`
	Message        string      `json:"message,omitempty"`
	Role           string      `json:"role,omitempty"`
	ReplicaIndex   *int        `json:"replica_index,omitempty"`
	CreatedAt      *string     `json:"created_at,omitempty"`
	Scheduled      *Scheduled  `json:"scheduled,omitempty"`
	ImagePull      *ImagePull  `json:"image_pull,omitempty"`
	StartedAt      *string     `json:"started_at,omitempty"`
	PendingSeconds *float64    `json:"pending_seconds,omitempty"`
	FinishedAt     *string     `json:"finished_at,omitempty"`
	DeletedAt      *string     `json:"deleted_at,omitempty"`
	UpdatedAt      *string     `json:"updated_at,omitempty"`
	Waiting        []Waiting   `json:"waiting,omitempty"`
	Stop           *Stop       `json:"stop"`
	Containers     []Container `json:"containers,omitempty"`
}

// Container is one container of a pod as telemetry-gateway's Pod informer last saw it, from
// workload_instances.containers. State is waiting, running or terminated, empty before the kubelet
// reports one; ExitCode, Signal, Reason, Message, StartedAt and FinishedAt are that state's.
// LastTermination is how the previous run of a container that restarted ended. Times are the
// node's kubelet's.
type Container struct {
	Name            string       `json:"name"`
	Image           string       `json:"image"`
	State           string       `json:"state"`
	RestartCount    int          `json:"restart_count"`
	ExitCode        *int         `json:"exit_code,omitempty"`
	Signal          *int         `json:"signal,omitempty"`
	Reason          string       `json:"reason,omitempty"`
	Message         string       `json:"message,omitempty"`
	StartedAt       *string      `json:"started_at,omitempty"`
	FinishedAt      *string      `json:"finished_at,omitempty"`
	LastTermination *Termination `json:"last_termination,omitempty"`
}

// Termination is how a container run ended: Kubernetes' lastState.terminated. Signal is set only
// when the kubelet reports one.
type Termination struct {
	ExitCode   int     `json:"exit_code"`
	Signal     *int    `json:"signal,omitempty"`
	Reason     string  `json:"reason,omitempty"`
	StartedAt  *string `json:"started_at,omitempty"`
	FinishedAt *string `json:"finished_at,omitempty"`
}

// storedContainer is one element of workload_instances.containers as telemetry-gateway writes it.
type storedContainer struct {
	Name         string `json:"name"`
	Image        string `json:"image"`
	RestartCount int    `json:"restart_count"`
	Current      *struct {
		State      string     `json:"state"`
		Reason     string     `json:"reason"`
		Message    string     `json:"message"`
		ExitCode   *int       `json:"exit_code"`
		Signal     *int       `json:"signal"`
		StartedAt  *time.Time `json:"started_at"`
		FinishedAt *time.Time `json:"finished_at"`
	} `json:"current"`
	LastTermination *struct {
		ExitCode   int        `json:"exit_code"`
		Signal     *int       `json:"signal"`
		Reason     string     `json:"reason"`
		StartedAt  *time.Time `json:"started_at"`
		FinishedAt *time.Time `json:"finished_at"`
	} `json:"last_termination"`
}

// decodeContainers reads workload_instances.containers; nil when it is empty or not as written.
func decodeContainers(raw []byte) []Container {
	if len(raw) == 0 {
		return nil
	}
	var stored []storedContainer
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil
	}
	out := make([]Container, 0, len(stored))
	for _, s := range stored {
		c := Container{Name: s.Name, Image: s.Image, RestartCount: s.RestartCount}
		if cur := s.Current; cur != nil {
			c.State, c.Reason, c.Message, c.ExitCode, c.Signal = cur.State, cur.Reason, cur.Message, cur.ExitCode, cur.Signal
			c.StartedAt, c.FinishedAt = formatTimePtr(cur.StartedAt), formatTimePtr(cur.FinishedAt)
		}
		if lt := s.LastTermination; lt != nil {
			c.LastTermination = &Termination{ExitCode: lt.ExitCode, Signal: lt.Signal, Reason: lt.Reason,
				StartedAt: formatTimePtr(lt.StartedAt), FinishedAt: formatTimePtr(lt.FinishedAt)}
		}
		out = append(out, c)
	}
	return out
}

// InstanceList is the body of GET /workloads/{uid}/instances: every instance of the workload, oldest
// first (by creation, then pod uid), without paging. Truncated says there were more than
// MaxInstances, of which the oldest are listed.
type InstanceList struct {
	WorkloadUID string     `json:"workload_uid"`
	Items       []Instance `json:"items"`
	Truncated   bool       `json:"truncated,omitempty"`
	Meta
}

// MaxInstances bounds the instances listed for one workload.
const MaxInstances = 5000

// storeSchema is which of the columns and tables that not every robust database has are there:
// workload_instances' containers and pod_status (telemetry-gateway's migration 0002), its
// fail_reason and fail_detail (Robust's workload-manager), and container_event (created by
// container-event-exporter on its start).
type storeSchema struct {
	containers, podStatus, failDetail, containerEvent bool
}

func (s storeSchema) complete() bool {
	return s.containers && s.podStatus && s.failDetail && s.containerEvent
}

const storeSchemaQuery = `SELECT
  EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('workload_instances') AND attname = 'containers' AND NOT attisdropped),
  EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('workload_instances') AND attname = 'pod_status' AND NOT attisdropped),
  (SELECT COUNT(*) = 2 FROM pg_attribute WHERE attrelid = to_regclass('workload_instances') AND attname IN ('fail_reason', 'fail_detail') AND NOT attisdropped),
  to_regclass('container_event') IS NOT NULL`

// storeSchema looks up storeSchema. Columns and tables are only ever added, so once all are found
// they are not looked up again.
func (a *API) storeSchema(ctx context.Context, db *sql.DB) (storeSchema, error) {
	if s := a.schema.Load(); s != nil {
		return *s, nil
	}
	var s storeSchema
	if err := db.QueryRowContext(ctx, storeSchemaQuery).Scan(&s.containers, &s.podStatus, &s.failDetail, &s.containerEvent); err != nil {
		return s, err
	}
	if s.complete() {
		a.schema.Store(&s)
	}
	return s, nil
}

// instancesQuery lists the instances of a workload; a column the database lacks reads NULL.
func instancesQuery(s storeSchema) string {
	containers, podStatus, failReason, failDetail := "NULL::jsonb", "NULL::jsonb", "NULL::text", "NULL::text"
	if s.containers {
		containers = "wi.containers"
	}
	if s.podStatus {
		podStatus = "wi.pod_status"
	}
	if s.failDetail {
		failReason, failDetail = "wi.fail_reason", "wi.fail_detail"
	}
	return `SELECT wi.instance_id, wi.name, COALESCE(wi.namespace, ''), COALESCE(wi.nodes, ''),
       COALESCE(wi.ip, ''), wi.state, COALESCE(wi.image, ''), wi.exit_code,
       wi.created_at, wi.start_time, wi.end_time, wi.updated_at, ` + containers + `, ` + podStatus + `,
       COALESCE(` + failReason + `, ''), COALESCE(` + failDetail + `, '')
FROM workload_instance_reference r
JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
WHERE r.workload_uid = $1
ORDER BY wi.created_at ASC NULLS LAST, wi.instance_id ASC
LIMIT $2`
}

func (a *API) handleWorkloadInstances(w http.ResponseWriter, r *http.Request) {
	wl, err := a.resolveWorkload(r.Context(), r.PathValue("uid"))
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	resp := &InstanceList{WorkloadUID: wl.UID, Items: []Instance{}}
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		schema, err := a.storeSchema(ctx, db)
		if err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, instancesQuery(schema), wl.UID, MaxInstances+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var signals []instanceSignals
		for rows.Next() {
			var (
				in                                  Instance
				exit                                sql.NullInt64
				created, started, finished, updated sql.NullTime
				containers, podStatus               []byte
				failReason, failDetail              string
			)
			if err := rows.Scan(&in.PodUID, &in.Name, &in.Namespace, &in.Node, &in.IP, &in.Phase, &in.Image,
				&exit, &created, &started, &finished, &updated, &containers, &podStatus, &failReason, &failDetail); err != nil {
				return err
			}
			if exit.Valid {
				code := int(exit.Int64)
				in.ExitCode = &code
			}
			in.CreatedAt, in.StartedAt = nullTime(created), nullTime(started)
			in.FinishedAt, in.UpdatedAt = nullTime(finished), nullTime(updated)
			in.Containers = decodeContainers(containers)
			bound := in.fillStatusFields(podStatus, containers, created, failReason, failDetail)
			resp.Items = append(resp.Items, in)
			sig := instanceSignals{pod: decodePodSignals(podStatus, failReason, failDetail), pullBound: bound}
			if finished.Valid {
				sig.end = &finished.Time
			}
			signals = append(signals, sig)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(resp.Items) > MaxInstances {
			resp.Items, resp.Truncated, signals = resp.Items[:MaxInstances], true, signals[:MaxInstances]
		}
		events, pulls := map[string]*Stop{}, map[string]*ImagePull{}
		if schema.containerEvent {
			pods, starts := make([]string, len(resp.Items)), make([]*time.Time, len(resp.Items))
			for i := range resp.Items {
				pods[i], starts[i] = resp.Items[i].PodUID, signals[i].pullBound
			}
			if events, err = instanceStopEvents(ctx, db, pods); err != nil {
				return err
			}
			if pulls, err = imagePulls(ctx, db, pods, starts); err != nil {
				return err
			}
		}
		for i := range resp.Items {
			resp.Items[i].Stop = instanceStop(events[resp.Items[i].PodUID], signals[i].pod, signals[i].end)
			resp.Items[i].ImagePull = pulls[resp.Items[i].PodUID]
		}
		return nil
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// instanceSignals is what an instance's stop is read from besides its stop event, and pullBound,
// which bounds the image pulls read for it.
type instanceSignals struct {
	pod       podSignals
	end       *time.Time
	pullBound *time.Time
}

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
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// EventObject is the object an event is about.
type EventObject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// EventSource is the component that reported an event, and its host.
type EventSource struct {
	Component string `json:"component"`
	Host      string `json:"host"`
}

// Event is one Kubernetes event as container-event-exporter keeps it in container_event. The
// timestamps are the reporting component's clock: the node's for kubelet, the control plane's for
// controllers.
type Event struct {
	EventUID       string      `json:"event_uid"`
	Namespace      string      `json:"namespace"`
	PodName        string      `json:"pod_name"`
	PodUID         string      `json:"pod_uid"`
	ContainerName  string      `json:"container_name"`
	Involved       EventObject `json:"involved"`
	Type           string      `json:"type"`
	Reason         string      `json:"reason"`
	Message        string      `json:"message"`
	FirstTimestamp string      `json:"first_timestamp"`
	LastTimestamp  string      `json:"last_timestamp"`
	Count          int         `json:"count"`
	Source         EventSource `json:"source"`
}

// EventList is the body of GET /events, newest last_timestamp first. Continue is empty on the last
// page. Truncated says the workload asked for has more than MaxEventObjects objects or
// MaxEventPods instances, of which the newest are covered.
type EventList struct {
	Items     []Event `json:"items"`
	Continue  string  `json:"continue"`
	Truncated bool    `json:"truncated,omitempty"`
	Meta
}

// Bounds of what GET /events?workload= covers.
const (
	// MaxEventObjects bounds the workload's own objects whose events are listed.
	MaxEventObjects = 200
	// MaxEventPods bounds the instances whose events are listed: the newest ones.
	MaxEventPods = 5000
)

// workloadObjectsQuery finds a workload's own objects: the rows that share its SaFE identity (the
// row SaFE pushed, whose uid is the SaFE uid, and every object labelled with its SaFE uid or id)
// and the rows below them by parent_uid, at most 8 levels; deleted rows included, since their
// events are kept. $1 is the uids of the resolved row and of its SaFE uid, $2 the SaFE uid and $3
// the SaFE id, both empty for a workload SaFE did not dispatch.
const workloadObjectsQuery = `WITH RECURSIVE own (uid, kind, name, namespace, depth) AS (
	SELECT w.uid, COALESCE(w.kind, ''), COALESCE(w.name, ''), COALESCE(w.namespace, ''), 0
	FROM workload w
	WHERE w.uid = ANY($1)
	   OR ($2 <> '' AND w.labels->>'` + LabelWorkloadUID + `' = $2)
	   OR ($3 <> '' AND (w.labels->>'` + LabelWorkloadID + `' = $3 OR (w.origin = '` + originSaFE + `' AND w.name = $3)))
	UNION
	SELECT c.uid, COALESCE(c.kind, ''), COALESCE(c.name, ''), COALESCE(c.namespace, ''), o.depth + 1
	FROM own o JOIN workload c ON c.parent_uid = o.uid
	WHERE o.depth < 8
)
SELECT DISTINCT uid, kind, name, namespace FROM own ORDER BY uid LIMIT $4`

// workloadPodsQuery finds the pods of a set of workload rows, newest first.
const workloadPodsQuery = `SELECT wi.instance_id
FROM workload_instance_reference r
JOIN workload_instances wi ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
WHERE r.infra_type = 'kubernetes' AND r.workload_uid = ANY($1)
GROUP BY wi.instance_id
ORDER BY MAX(wi.created_at) DESC NULLS LAST, wi.instance_id
LIMIT $2`

type eventObject struct{ kind, name, namespace string }

// workloadEventScope is what GET /events?workload= lists the events of: the objects of the workload
// and the uids of its pods.
type workloadEventScope struct {
	objects   []eventObject
	pods      []string
	truncated bool
}

// cond is the condition on container_event that selects the events of s, nil when s is empty. It
// stays on the indexes: pod_uid = ANY(...) on (pod_uid, last_timestamp) and each object on
// (namespace, last_timestamp).
func (s *workloadEventScope) cond() (string, []any) {
	var arms []string
	var args []any
	if len(s.pods) > 0 {
		arms = append(arms, "pod_uid = ANY(?)")
		args = append(args, pq.Array(s.pods))
	}
	if len(s.objects) > 0 {
		tuples := make([]string, len(s.objects))
		for i, o := range s.objects {
			tuples[i] = "(?, ?, ?)"
			args = append(args, o.kind, o.name, o.namespace)
		}
		arms = append(arms, "(involved_kind, involved_name, namespace) IN ("+strings.Join(tuples, ", ")+")")
	}
	if len(arms) == 0 {
		return "", nil
	}
	return "(" + strings.Join(arms, " OR ") + ")", args
}

// workloadEvents resolves key as GET /workloads/{uid} does and gathers its objects and pods.
func (a *API) workloadEvents(ctx context.Context, key string) (*workloadEventScope, error) {
	wl, err := a.resolveWorkload(ctx, key)
	if err != nil {
		return nil, err
	}
	uids := []string{wl.UID}
	if wl.SafeUID != "" && wl.SafeUID != wl.UID {
		uids = append(uids, wl.SafeUID)
	}
	s := &workloadEventScope{}
	err = a.stores.Postgres.Do(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, workloadObjectsQuery, pq.Array(uids), wl.SafeUID, wl.ID, MaxEventObjects+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var rowUIDs []string
		seen := map[eventObject]bool{}
		for rows.Next() {
			var uid string
			var o eventObject
			if err := rows.Scan(&uid, &o.kind, &o.name, &o.namespace); err != nil {
				return err
			}
			if len(rowUIDs) == MaxEventObjects {
				s.truncated = true
				break
			}
			rowUIDs = append(rowUIDs, uid)
			if o.kind != "" && o.name != "" && !seen[o] {
				seen[o] = true
				s.objects = append(s.objects, o)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()

		pods, err := db.QueryContext(ctx, workloadPodsQuery, pq.Array(rowUIDs), MaxEventPods+1)
		if err != nil {
			return err
		}
		defer pods.Close()
		for pods.Next() {
			var uid string
			if err := pods.Scan(&uid); err != nil {
				return err
			}
			if len(s.pods) == MaxEventPods {
				s.truncated = true
				break
			}
			s.pods = append(s.pods, uid)
		}
		return pods.Err()
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

const eventColumns = `id, COALESCE(event_uid, ''), namespace, pod_name, COALESCE(pod_uid, ''), COALESCE(container_name, ''),
       COALESCE(involved_kind, ''), COALESCE(involved_name, ''), COALESCE(involved_uid, ''),
       event_type, COALESCE(reason, ''), COALESCE(message, ''), first_timestamp, last_timestamp,
       COALESCE(count, 1), COALESCE(source_component, ''), COALESCE(source_host, '')`

func (a *API) handleListEvents(w http.ResponseWriter, r *http.Request) {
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
	var afterID int64
	if after != nil {
		if afterID, err = strconv.ParseInt(after.ID, 10, 64); err != nil {
			a.writeError(w, r, invalidArgument("continue is not a token this server returned"))
			return
		}
	}

	var scope *workloadEventScope
	if key := q.Get("workload"); key != "" {
		if scope, err = a.workloadEvents(r.Context(), key); err != nil {
			a.writeError(w, r, err)
			return
		}
	}

	var f where
	f.eq("namespace", q.Get("namespace"))
	f.eq("pod_uid", q.Get("pod_uid"))
	f.eq("pod_name", q.Get("pod_name"))
	f.eq("involved_kind", q.Get("involved_kind"))
	f.eq("involved_name", q.Get("involved_name"))
	f.eq("reason", q.Get("reason"))
	resp := &EventList{Items: []Event{}}
	if scope != nil {
		cond, args := scope.cond()
		if cond == "" {
			a.writeJSON(w, http.StatusOK, resp)
			return
		}
		f.add(cond, args...)
		resp.Truncated = scope.truncated
	}
	// Events seen during [start, end]: first seen by end and last seen from start on.
	if !end.IsZero() {
		f.add("first_timestamp <= ?", end)
	}
	if !start.IsZero() {
		f.add("last_timestamp >= ?", start)
	}
	if after != nil {
		f.add("(last_timestamp < ? OR (last_timestamp = ? AND id < ?))", after.T, after.T, afterID)
	}
	query := "SELECT " + eventColumns + " FROM container_event" + f.sql() +
		fmt.Sprintf(" ORDER BY last_timestamp DESC, id DESC LIMIT %d", limit+1)

	type row struct {
		id   int64
		last time.Time
	}
	var keys []row
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query, f.args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				e           Event
				k           row
				first, last time.Time
			)
			if err := rows.Scan(&k.id, &e.EventUID, &e.Namespace, &e.PodName, &e.PodUID, &e.ContainerName,
				&e.Involved.Kind, &e.Involved.Name, &e.Involved.UID, &e.Type, &e.Reason, &e.Message,
				&first, &last, &e.Count, &e.Source.Component, &e.Source.Host); err != nil {
				return err
			}
			k.last = last
			e.FirstTimestamp, e.LastTimestamp = formatTime(first), formatTime(last)
			resp.Items = append(resp.Items, e)
			keys = append(keys, k)
		}
		return rows.Err()
	})
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	if len(resp.Items) > limit {
		resp.Items = resp.Items[:limit]
		last := keys[limit-1]
		resp.Continue = cursor{T: last.last, ID: strconv.FormatInt(last.id, 10)}.encode()
	}
	a.writeJSON(w, http.StatusOK, resp)
}

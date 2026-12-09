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
	"time"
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
// page.
type EventList struct {
	Items    []Event `json:"items"`
	Continue string  `json:"continue"`
	Meta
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

	var f where
	f.eq("namespace", q.Get("namespace"))
	f.eq("pod_uid", q.Get("pod_uid"))
	f.eq("pod_name", q.Get("pod_name"))
	f.eq("involved_kind", q.Get("involved_kind"))
	f.eq("involved_name", q.Get("involved_name"))
	f.eq("reason", q.Get("reason"))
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
	resp := &EventList{Items: []Event{}}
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

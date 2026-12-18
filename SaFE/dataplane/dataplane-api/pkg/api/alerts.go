/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/lib/pq"
)

// Alert is one firing of an alert as alert_events records it, from fired_at to resolved_at. The
// firings of one alert share its fingerprint.
type Alert struct {
	ID          int64  `json:"id"`
	Fingerprint string `json:"fingerprint"`
	AlertName   string `json:"alert_name"`
	Severity    string `json:"severity"`
	// Status is firing or resolved.
	Status string `json:"status"`
	// Source is metric, log, agent or dataplane-api.
	Source string `json:"source"`
	// NodeName and WorkloadID are what the alert is about; WorkloadID is the uid of the top workload,
	// SaFE's for a SaFE Workload.
	NodeName    string            `json:"node_name"`
	WorkloadID  string            `json:"workload_id"`
	Message     string            `json:"message"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	FiredAt     string            `json:"fired_at"`
	ResolvedAt  *string           `json:"resolved_at"`
	// LastSeen is when a source last reported the alert firing.
	LastSeen string `json:"last_seen"`
	// Firings is, with latest=true, how many times the alert fired in the range; this is its newest firing.
	Firings int `json:"firings,omitempty"`
}

// AlertList is the body of GET /alerts, newest fired_at first. Continue is empty on the last page.
type AlertList struct {
	Items    []Alert `json:"items"`
	Continue string  `json:"continue"`
	Meta
}

// AlertResponse is the body of GET /alerts/{id}.
type AlertResponse struct {
	Alert
	Meta
}

// fingerprintPattern is a fingerprint or its prefix of at least 16 hex digits, as the alert center's ids hold.
var fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

const alertColumns = `id, COALESCE(fingerprint, ''), alert_name, COALESCE(severity, ''), status, COALESCE(source, ''),
       COALESCE(node_name, ''), COALESCE(workload_id, ''), COALESCE(message, ''), labels, annotations,
       fired_at, resolved_at, last_seen`

// scanAlert reads a row of alertColumns, and with firings the column after them.
func scanAlert(row interface{ Scan(...any) error }, firings bool) (Alert, time.Time, error) {
	var (
		a                   Alert
		labels, annotations []byte
		fired, seen         time.Time
		resolved            sql.NullTime
	)
	dest := []any{&a.ID, &a.Fingerprint, &a.AlertName, &a.Severity, &a.Status, &a.Source, &a.NodeName,
		&a.WorkloadID, &a.Message, &labels, &annotations, &fired, &resolved, &seen}
	if firings {
		dest = append(dest, &a.Firings)
	}
	if err := row.Scan(dest...); err != nil {
		return a, fired, err
	}
	a.Labels, a.Annotations = stringMap(labels), stringMap(annotations)
	a.FiredAt, a.LastSeen = formatTime(fired), formatTime(seen)
	if resolved.Valid {
		a.ResolvedAt = formatTimePtr(&resolved.Time)
	}
	return a, fired, nil
}

// stringMap decodes a JSONB object of strings; an absent, null or unreadable one is empty, and a value
// that is not a string is left out.
func stringMap(b []byte) map[string]string {
	m := map[string]string{}
	var raw map[string]any
	if len(b) == 0 || json.Unmarshal(b, &raw) != nil {
		return m
	}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			m[k] = s
		}
	}
	return m
}

func (a *API) handleListAlerts(w http.ResponseWriter, r *http.Request) {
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
	status := q.Get("status")
	if status != "" && status != "firing" && status != "resolved" {
		a.writeError(w, r, invalidArgument("status %q is not firing or resolved", status))
		return
	}

	latest := false
	if s := q.Get("latest"); s != "" {
		if latest, err = strconv.ParseBool(s); err != nil {
			a.writeError(w, r, invalidArgument("latest %q is not a bool", s))
			return
		}
	}
	fingerprint := q.Get("fingerprint")
	if fingerprint != "" && !fingerprintPattern.MatchString(fingerprint) {
		a.writeError(w, r, invalidArgument("fingerprint %q is not 16 to 64 hex digits", fingerprint))
		return
	}

	var f where
	if !latest {
		f.eq("status", status)
	}
	f.eq("severity", q.Get("severity"))
	f.eq("source", q.Get("source"))
	f.eq("alert_name", q.Get("alert_name"))
	f.eq("node_name", q.Get("node"))
	if key := q.Get("workload"); key != "" {
		ids, err := a.alertWorkloadIDs(r.Context(), key)
		if err != nil {
			a.writeError(w, r, err)
			return
		}
		f.add("workload_id = ANY(?)", pq.Array(ids))
	}
	if len(fingerprint) == 64 {
		f.eq("fingerprint", fingerprint)
	} else if fingerprint != "" {
		// A range rather than LIKE, which can use the (fingerprint, status) index only under the C collation: the
		// fingerprints are lower-case hex, all below "g" in any collation.
		f.add("fingerprint >= ?", fingerprint)
		f.add("fingerprint < ?", fingerprint+"g")
	}
	// Alerts firing during [start, end]: fired by end and not resolved before start.
	if !end.IsZero() {
		f.add("fired_at <= ?", end)
	}
	if !start.IsZero() {
		f.add("(resolved_at IS NULL OR resolved_at >= ?)", start)
	}
	cursorCond := "(fired_at < ? OR (fired_at = ? AND id < ?))"
	order := fmt.Sprintf(" ORDER BY fired_at DESC, id DESC LIMIT %d", limit+1)
	var query string
	args := f.args
	if latest {
		// The newest firing of each alert, with how many it had in the range; the state and the cursor apply
		// to that firing.
		f.add("fingerprint <> ''")
		outer := where{args: f.args}
		outer.add("rn = 1")
		outer.eq("status", status)
		if after != nil {
			outer.add(cursorCond, after.T, after.T, afterID)
		}
		query = "SELECT " + alertColumns + ", firings FROM (SELECT *, COUNT(*) OVER (PARTITION BY fingerprint) AS firings, " +
			"ROW_NUMBER() OVER (PARTITION BY fingerprint ORDER BY fired_at DESC, id DESC) AS rn FROM alert_events" +
			f.sql() + ") t" + outer.sql() + order
		args = outer.args
	} else {
		if after != nil {
			f.add(cursorCond, after.T, after.T, afterID)
		}
		query = "SELECT " + alertColumns + " FROM alert_events" + f.sql() + order
		args = f.args
	}

	resp := &AlertList{Items: []Alert{}}
	var fired []time.Time
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, t, err := scanAlert(rows, latest)
			if err != nil {
				return err
			}
			resp.Items = append(resp.Items, item)
			fired = append(fired, t)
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
		resp.Continue = cursor{T: fired[limit-1], ID: strconv.FormatInt(last.ID, 10)}.encode()
	}
	a.writeJSON(w, http.StatusOK, resp)
}

// alertWorkloadIDs are the workload_id values of the alerts of the workload a key names, as GET
// /workloads/{uid} and /events resolve it (the SaFE id, the SaFE uid or the object's uid): an alert is
// recorded under the uid of the top object on the cluster, or under the SaFE uid. A key that names no
// workload, such as one whose rows are gone, is matched as it is.
func (a *API) alertWorkloadIDs(ctx context.Context, key string) ([]string, error) {
	ids := []string{key}
	wl, err := a.resolveWorkload(ctx, key)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.code == CodeNotFound {
		return ids, nil
	}
	if err != nil {
		return nil, err
	}
	for _, id := range []string{wl.UID, wl.SafeUID} {
		if id != "" && id != key {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (a *API) handleGetAlert(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		a.writeError(w, r, invalidArgument("alert id %q is not a positive integer", r.PathValue("id")))
		return
	}
	resp := &AlertResponse{}
	found := true
	err = a.stores.Postgres.Do(r.Context(), func(ctx context.Context, db *sql.DB) error {
		var err error
		resp.Alert, _, err = scanAlert(db.QueryRowContext(ctx, "SELECT "+alertColumns+" FROM alert_events WHERE id = $1", id), false)
		if errors.Is(err, sql.ErrNoRows) {
			found, err = false, nil
		}
		return err
	})
	if err == nil && !found {
		err = notFound("no alert %d", id)
	}
	if err != nil {
		a.writeError(w, r, err)
		return
	}
	a.writeJSON(w, http.StatusOK, resp)
}

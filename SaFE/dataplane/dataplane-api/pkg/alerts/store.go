/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/internal/workloadsql"
)

// store is alert_events and the workload tables of the robust database, on sessions that may write.
type store struct {
	db *sql.DB
}

// record is an alert as its Alert object shows it: its newest row, the firing one while it fires,
// and how many times it has started firing.
type record struct {
	Event
	count int64
}

const eventColumns = `e.id, e.alert_name, COALESCE(e.severity, ''), e.status, COALESCE(e.source, ''),
       COALESCE(e.workload_id, ''), COALESCE(e.node_name, ''), COALESCE(e.fingerprint, ''), COALESCE(e.message, ''),
       e.labels, e.annotations, e.fired_at, e.resolved_at, e.last_seen,
       (SELECT COUNT(*) FROM alert_events c WHERE c.fingerprint = e.fingerprint)`

type scanner interface{ Scan(dest ...any) error }

func scanRecord(row scanner) (*record, error) {
	var (
		r                   record
		labels, annotations []byte
		resolved            sql.NullTime
	)
	if err := row.Scan(&r.ID, &r.AlertName, &r.Severity, &r.Status, &r.Source, &r.WorkloadID, &r.NodeName,
		&r.Fingerprint, &r.Message, &labels, &annotations, &r.FiredAt, &resolved, &r.LastSeen, &r.count); err != nil {
		return nil, err
	}
	if resolved.Valid {
		r.ResolvedAt = &resolved.Time
	}
	r.Labels, r.Annotations = decodeMap(labels), decodeMap(annotations)
	return &r, nil
}

func decodeMap(b []byte) map[string]string {
	var m map[string]string
	if len(b) > 0 {
		_ = json.Unmarshal(b, &m)
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// encodeMap is a map as a JSONB parameter: an empty one is empty, an object for a column that should
// always hold one or nil, bound as NULL. A nil []byte would be sent as an empty string, which is
// not JSON, and fail the statement.
func encodeMap(m map[string]string, empty any) any {
	if len(m) == 0 {
		return empty
	}
	b, err := json.Marshal(m)
	if err != nil {
		return empty
	}
	return b
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// fired is what recording a report of a firing alert changed.
type fired struct {
	// isNew is set when the alert was not firing: a row was inserted.
	isNew bool
	// prevSeen and seen are when the alert was last reported before and now.
	prevSeen, seen time.Time
}

// severityRankSQL is severityRank of the stored row's severity.
const severityRankSQL = `CASE lower(e.severity) WHEN 'critical' THEN 2 WHEN 'warning' THEN 1 ELSE 0 END`

// errOtherSource refuses a report of an alert that fires from another source: a fingerprint is taken
// over labels its sender chooses, so without it one source could change or resolve another's alert,
// an agent check's among them.
var errOtherSource = fmt.Errorf("%w: the alert fires from another source", errRejected)

// fire records a report of a firing alert: it refreshes the firing row of ev's fingerprint or inserts
// one. A lock on the fingerprint for the transaction keeps two replicas given the same alert at
// once from both inserting.
func (s *store) fire(ctx context.Context, ev *Event) (fired, error) {
	var out fired
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, ev.Fingerprint); err != nil {
		return out, err
	}
	var source string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(source, '') FROM alert_events
		WHERE fingerprint = $1 AND status = 'firing' LIMIT 1`, ev.Fingerprint).Scan(&source)
	switch {
	case err == nil && source != ev.Source:
		return out, errOtherSource
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return out, err
	}
	labels, annotations := encodeMap(ev.Labels, []byte("{}")), encodeMap(ev.Annotations, nil)
	// Two alerts of one fingerprint firing at once (one condition from two jobs, at two severities)
	// would take turns in the row and the object: the more severe report's values are kept, a less
	// severe one only refreshes last_seen.
	keep := severityRankSQL + ` > $8`
	err = tx.QueryRowContext(ctx, `UPDATE alert_events e
		SET severity = CASE WHEN `+keep+` THEN e.severity ELSE $2 END,
		    message = CASE WHEN `+keep+` THEN e.message ELSE $3 END,
		    labels = CASE WHEN `+keep+` THEN e.labels ELSE $4 END,
		    annotations = CASE WHEN `+keep+` THEN e.annotations ELSE $5 END,
		    node_name = $6, workload_id = $7, last_seen = NOW()
		FROM (SELECT MAX(last_seen) AS prev FROM alert_events WHERE fingerprint = $1 AND status = 'firing') p
		WHERE e.fingerprint = $1 AND e.status = 'firing'
		RETURNING p.prev, e.last_seen`,
		ev.Fingerprint, ev.Severity, ev.Message, labels, annotations, nullIfEmpty(ev.NodeName), nullIfEmpty(ev.WorkloadID),
		severityRank(ev.Severity),
	).Scan(&out.prevSeen, &out.seen)
	if errors.Is(err, sql.ErrNoRows) {
		out.isNew = true
		err = tx.QueryRowContext(ctx, `INSERT INTO alert_events
			(alert_name, severity, status, source, workload_id, node_name, message, labels, annotations, fingerprint, fired_at, last_seen)
			VALUES ($1, $2, 'firing', $3, $4, $5, $6, $7, $8, $9, $10, NOW())
			RETURNING last_seen`,
			ev.AlertName, ev.Severity, ev.Source, nullIfEmpty(ev.WorkloadID), nullIfEmpty(ev.NodeName), ev.Message,
			labels, annotations, ev.Fingerprint, ev.FiredAt,
		).Scan(&out.seen)
		out.prevSeen = out.seen
	}
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}

// resolve marks the alert with the fingerprint resolved, when it fires from source, and reports
// whether that changed it. With endsAt, when the sender says the alert ended, it stays firing if it was
// reported firing more than skew after that: a sibling of the fingerprint that fires on, or a resolved
// report overtaken by a newer firing one. The caller gives StaleAfter as skew: vmalert's endsAt is the
// evaluation's time, its evaluation delay (30 s) and the group's phase in its interval before the
// report, and the sender's clock against the database's.
//
// An alert resolveStale resolved meanwhile, whose source is back and reports that it ended, resolves now: it is no longer
// stale (Module.stale), and it gets its object back if that was deleted ResolvedTTL after the stale end.
func (s *store) resolve(ctx context.Context, fingerprint, source string, endsAt time.Time, skew time.Duration) (bool, error) {
	var ends any
	if !endsAt.IsZero() {
		ends = endsAt.Add(skew)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW()
		WHERE fingerprint = $1 AND status = 'firing' AND COALESCE(source, '') = $2
		  AND ($3::timestamptz IS NULL OR last_seen <= $3::timestamptz)`, fingerprint, source, ends)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); n > 0 || err != nil {
		return n > 0, err
	}
	res, err = s.db.ExecContext(ctx, `UPDATE alert_events SET resolved_at = NOW(), last_seen = NOW()
		WHERE id = (SELECT id FROM alert_events WHERE fingerprint = $1 ORDER BY (status = 'firing') DESC, id DESC LIMIT 1)
		  AND status = 'resolved' AND COALESCE(source, '') = $2
		  AND resolved_at - last_seen > make_interval(secs => $4)
		  AND ($3::timestamptz IS NULL OR last_seen <= $3::timestamptz)`, fingerprint, source, ends, skew.Seconds())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// resolveStale resolves the firing alerts no source has reported for after, and returns their
// fingerprints. It is keyed on the stored last_seen, so it resolves the alerts of a source that
// stopped while dataplane-api was down too, and those written before the fingerprint column was.
func (s *store) resolveStale(ctx context.Context, after time.Duration) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE alert_events SET status = 'resolved', resolved_at = NOW()
		WHERE status = 'firing' AND last_seen < NOW() - make_interval(secs => $1)
		RETURNING COALESCE(fingerprint, '')`, after.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			return nil, err
		}
		if fp != "" {
			out = append(out, fp)
		}
	}
	return out, rows.Err()
}

// deleteOld deletes at most limit rows of alerts that ended and started more than retention ago,
// and returns how many it deleted. fired_at is the sender's startsAt, so an alert that started long ago
// and ended now keeps its row, and its object, until it has been over for retention too.
func (s *store) deleteOld(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM alert_events WHERE id IN (
		SELECT id FROM alert_events WHERE status <> 'firing' AND fired_at < NOW() - make_interval(secs => $1)
		  AND COALESCE(resolved_at, last_seen) < NOW() - make_interval(secs => $1) LIMIT $2)`,
		retention.Seconds(), limit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// current returns the alerts that have an object: firing, or resolved within ttl, each its newest row
// with the count of its firings; at most limit of them, in the order of sortRecords, so a sweep holds
// no more rows than it writes objects. The (status, resolved_at) index keeps the query off the
// resolved rows of 180 days, and the count is taken once per alert returned.
func (s *store) current(ctx context.Context, ttl time.Duration, limit int) ([]*record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+eventColumns+`
		FROM (SELECT e.* FROM (SELECT DISTINCT ON (fingerprint) * FROM alert_events
		            WHERE fingerprint <> '' AND (status = 'firing'
		                  OR (status = 'resolved' AND resolved_at > NOW() - make_interval(secs => $1::float8)))
		            ORDER BY fingerprint, (status = 'firing') DESC, id DESC) e
		      ORDER BY (COALESCE(e.source, '') = $2) DESC, (e.status = 'firing') DESC, `+severityRankSQL+` DESC,
		               e.id, e.fingerprint
		      LIMIT $3) e`, ttl.Seconds(), SourceSelf, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// record returns the alert with the fingerprint, nil if it has no row.
func (s *store) record(ctx context.Context, fingerprint string) (*record, error) {
	r, err := scanRecord(s.db.QueryRowContext(ctx, `SELECT `+eventColumns+`
		FROM alert_events e WHERE e.fingerprint = $1
		ORDER BY (e.status = 'firing') DESC, e.id DESC LIMIT 1`, fingerprint))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// workloadRef is a workload as an Alert's subject names it.
type workloadRef struct {
	name, namespace string
	// safe is set for a SaFE Workload, whose uid is SaFE's.
	safe bool
	// child is the uid of the newest object directly under the workload: for a SaFE Workload, the
	// object on the cluster.
	child string
}

// workloads returns the workloads with the uids that are known.
func (s *store) workloads(ctx context.Context, uids []string) (map[string]workloadRef, error) {
	out := map[string]workloadRef{}
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT w.uid, COALESCE(w.name, ''), COALESCE(w.namespace, ''),
		       `+workloadsql.IsSaFE+`,
		       COALESCE((SELECT c.uid FROM workload c WHERE c.parent_uid = w.uid
		                 ORDER BY c.deleted_at IS NULL DESC, c.created_at DESC LIMIT 1), '')
		FROM workload w WHERE w.uid = ANY($1)`, pq.Array(uids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var w workloadRef
		if err := rows.Scan(&uid, &w.name, &w.namespace, &w.safe, &w.child); err != nil {
			return nil, err
		}
		out[uid] = w
	}
	return out, rows.Err()
}

// safeWorkload returns the uid of the workload SaFE knows as id, "" when it is not known.
func (s *store) safeWorkload(ctx context.Context, id string) (string, error) {
	var uid string
	err := s.db.QueryRowContext(ctx, `SELECT w.uid FROM workload w WHERE w.name = $1 AND `+workloadsql.IsSaFE+`
		ORDER BY w.deleted_at IS NULL DESC, w.created_at DESC LIMIT 1`, id).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return uid, err
}

// podWorkload returns the uid of the top workload of a pod, by its uid or else its namespace and
// name; "" when it is not known.
func (s *store) podWorkload(ctx context.Context, podUID, namespace, pod string) (string, error) {
	const top = `SELECT w.uid FROM workload_instance_reference r JOIN workload w ON w.uid = r.workload_uid
		WHERE r.infra_type = 'kubernetes' AND r.instance_id = %s AND w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)
		LIMIT 1`
	var row *sql.Row
	switch {
	case podUID != "":
		row = s.db.QueryRowContext(ctx, fmt.Sprintf(top, "$1"), podUID)
	case pod != "" && namespace != "":
		row = s.db.QueryRowContext(ctx, fmt.Sprintf(top, `(SELECT wi.instance_id FROM workload_instances wi
			WHERE wi.infra_type = 'kubernetes' AND wi.namespace = $1 AND wi.name = $2
			ORDER BY wi.created_at DESC LIMIT 1)`), namespace, pod)
	default:
		return "", nil
	}
	var uid string
	err := row.Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return uid, err
}

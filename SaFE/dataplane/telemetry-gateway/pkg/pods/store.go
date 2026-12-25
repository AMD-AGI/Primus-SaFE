/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// Store writes what Pods are recorded as into the robust database.
type Store struct {
	db *sql.DB
}

// NewStore returns a Store on db.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// upsertSafeWorkloadSQL writes the SaFE workload a Pod belongs to. SaFE's
// workload push (robust-api's /api/v1/workloads/sync) writes the same row, and
// robust-api, which keeps running after a cluster's cutover, tells its pushed
// rows by kind = 'Workload'. So the kind of a pushed row (kind 'Workload' or
// origin 'primus-safe') is never changed from here; the Pod's kind goes into a
// row the push has not written, and the owner rows and the pod index carry the
// Pod's kind either way. name, namespace (the workspace) and user_name are
// overwritten whenever the Pod has them. What only the push has is never
// written from here, so the push fills it: labels (which hold the display
// name), annotations, gpu_request, phase, end_at, origin, sync_version,
// created_at, parent_uid and deleted_at. root_uid is set only when it is empty.
const upsertSafeWorkloadSQL = `
	INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid, user_name, updated_at)
	VALUES ($1, 'kubernetes', $2, $3, $4, NULL, $1, $5, NOW())
	ON CONFLICT (uid) DO UPDATE SET
		infra_type = 'kubernetes',
		kind       = CASE WHEN workload.kind = 'Workload' OR workload.origin = 'primus-safe' THEN workload.kind ELSE COALESCE(NULLIF(EXCLUDED.kind, ''), workload.kind) END,
		name       = COALESCE(NULLIF(EXCLUDED.name, ''), workload.name),
		namespace  = COALESCE(NULLIF(EXCLUDED.namespace, ''), workload.namespace),
		user_name  = COALESCE(NULLIF(EXCLUDED.user_name, ''), workload.user_name),
		root_uid   = COALESCE(NULLIF(workload.root_uid, ''), workload.uid),
		updated_at = NOW()`

// safeChainSQL reads a SaFE workload's parent chain, the workload first and the
// root last, as workload-manager and robust-api walk it: by parent_uid, at
// most 8 levels, live parents only.
const safeChainSQL = `
	WITH RECURSIVE chain AS (
		SELECT uid, parent_uid, name, namespace, user_name, kind, 0 AS depth
		FROM workload WHERE uid = $1
		UNION ALL
		SELECT p.uid, p.parent_uid, p.name, p.namespace, p.user_name, p.kind, c.depth + 1
		FROM chain c JOIN workload p ON p.uid = c.parent_uid
		WHERE c.depth < 8 AND p.deleted_at IS NULL
	)
	SELECT uid, COALESCE(name, ''), COALESCE(namespace, ''), COALESCE(user_name, ''), COALESCE(kind, '')
	FROM chain ORDER BY depth`

// workloadByNameSQL finds the SaFE workload of a Pod that carries only its
// name, as robust-api resolves a name: the most recently updated live
// workload of that name, here also in the Pod's workspace.
const workloadByNameSQL = `
	SELECT uid FROM workload
	WHERE name = $1 AND namespace = $2 AND infra_type = 'kubernetes' AND deleted_at IS NULL
	  AND (origin = 'primus-safe' OR kind = 'Workload')
	ORDER BY updated_at DESC LIMIT 1`

// upsertOwnerSQL writes one object of a Pod's owner chain, with workload-manager's
// rules: an empty field or a NULL JSON never overwrites a stored value.
const upsertOwnerSQL = `
	INSERT INTO workload (uid, infra_type, kind, name, namespace, parent_uid, root_uid, user_name, labels, annotations, updated_at)
	VALUES ($1, 'kubernetes', $2, $3, $4, $5, $6, $7, $8, $9, NOW())
	ON CONFLICT (uid) DO UPDATE SET
		infra_type  = COALESCE(NULLIF(EXCLUDED.infra_type, ''), workload.infra_type),
		kind        = COALESCE(NULLIF(EXCLUDED.kind, ''), workload.kind),
		name        = COALESCE(NULLIF(EXCLUDED.name, ''), workload.name),
		namespace   = COALESCE(NULLIF(EXCLUDED.namespace, ''), workload.namespace),
		parent_uid  = COALESCE(NULLIF(EXCLUDED.parent_uid, ''), workload.parent_uid),
		root_uid    = COALESCE(NULLIF(EXCLUDED.root_uid, ''), workload.root_uid),
		user_name   = COALESCE(NULLIF(EXCLUDED.user_name, ''), workload.user_name),
		labels      = COALESCE(EXCLUDED.labels, workload.labels),
		annotations = COALESCE(EXCLUDED.annotations, workload.annotations),
		deleted_at  = NULL,
		updated_at  = NOW()`

// upsertInstanceSQL writes a Pod as its instance, with workload-manager's
// column meanings and rules: instance_id is the Pod uid, name the Pod name,
// kind the top owner's kind, parent_id the immediate owner's uid, labels and
// annotations the top owner's, with the Pod's own workload identity
// (withIdentityLabels). state is always the Pod's; an empty or NULL
// value never overwrites a stored one; created_at is the Pod's creation time
// and is written only with the row. containers is merged by container name:
// each key the Pod reports replaces the stored one, a key it leaves out (an
// unreported state, no last termination) keeps the stored one, and a container
// it no longer reports is kept after the reported ones. pod_status is merged by
// key the same way, except deletion and first_running_at, of which the first
// one recorded is kept, and waiting, to which the reason the Pod waits for now
// ($21) is added unless a recorded one has its reason, up to 20 reasons.
const upsertInstanceSQL = `
	INSERT INTO workload_instances (
		instance_id, infra_type, name, namespace, kind, parent_id, user_name, image,
		state, nodes, gpu_allocated, command, start_time, end_time, exit_code,
		labels, annotations, ip, created_at, containers, pod_status, updated_at
	) VALUES ($1, 'kubernetes', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17,
		COALESCE($18, NOW()), $19, $20, NOW())
	ON CONFLICT (infra_type, instance_id) DO UPDATE SET
		containers    = CASE WHEN EXCLUDED.containers IS NULL OR workload_instances.containers IS NULL THEN COALESCE(EXCLUDED.containers, workload_instances.containers) ELSE (SELECT jsonb_agg(COALESCE(o.c, '{}'::jsonb) || COALESCE(n.c, '{}'::jsonb) ORDER BY n.i NULLS LAST, o.i) FROM jsonb_array_elements(EXCLUDED.containers) WITH ORDINALITY AS n(c, i) FULL JOIN jsonb_array_elements(workload_instances.containers) WITH ORDINALITY AS o(c, i) ON n.c->>'name' = o.c->>'name') END,
		pod_status    = CASE WHEN EXCLUDED.pod_status IS NULL OR workload_instances.pod_status IS NULL THEN COALESCE(EXCLUDED.pod_status, workload_instances.pod_status) ELSE workload_instances.pod_status || EXCLUDED.pod_status
			|| jsonb_strip_nulls(jsonb_build_object('deletion', workload_instances.pod_status->'deletion', 'first_running_at', workload_instances.pod_status->'first_running_at'))
			|| jsonb_strip_nulls(jsonb_build_object('waiting', CASE
				WHEN $21::jsonb IS NULL THEN workload_instances.pod_status->'waiting'
				WHEN COALESCE(workload_instances.pod_status->'waiting', '[]'::jsonb) @> jsonb_build_array(jsonb_build_object('reason', $21::jsonb->>'reason'))
				  OR jsonb_array_length(COALESCE(workload_instances.pod_status->'waiting', '[]'::jsonb)) >= 20
				  THEN workload_instances.pod_status->'waiting'
				ELSE COALESCE(workload_instances.pod_status->'waiting', '[]'::jsonb) || jsonb_build_array($21::jsonb) END)) END,
		name          = COALESCE(NULLIF(EXCLUDED.name, ''), workload_instances.name),
		namespace     = COALESCE(EXCLUDED.namespace, workload_instances.namespace),
		kind          = COALESCE(EXCLUDED.kind, workload_instances.kind),
		parent_id     = COALESCE(NULLIF(EXCLUDED.parent_id, ''), workload_instances.parent_id),
		user_name     = COALESCE(EXCLUDED.user_name, workload_instances.user_name),
		image         = COALESCE(EXCLUDED.image, workload_instances.image),
		state         = EXCLUDED.state,
		nodes         = COALESCE(EXCLUDED.nodes, workload_instances.nodes),
		gpu_allocated = CASE WHEN EXCLUDED.gpu_allocated > 0 THEN EXCLUDED.gpu_allocated ELSE workload_instances.gpu_allocated END,
		command       = COALESCE(EXCLUDED.command, workload_instances.command),
		start_time    = COALESCE(EXCLUDED.start_time, workload_instances.start_time),
		end_time      = COALESCE(EXCLUDED.end_time, workload_instances.end_time),
		exit_code     = COALESCE(EXCLUDED.exit_code, workload_instances.exit_code),
		labels        = COALESCE(EXCLUDED.labels, workload_instances.labels),
		annotations   = COALESCE(EXCLUDED.annotations, workload_instances.annotations),
		ip            = COALESCE(NULLIF(EXCLUDED.ip, ''), workload_instances.ip),
		updated_at    = NOW()`

// upsertReferencesSQL links the Pod to every workload above it. Links are
// never removed: they record which workload the instance belonged to.
const upsertReferencesSQL = `
	INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid, updated_at)
	SELECT 'kubernetes', $1, u, NOW() FROM unnest($2::text[]) AS u
	ON CONFLICT (infra_type, instance_id, workload_uid) DO UPDATE SET updated_at = NOW()`

// closeInstanceSQL closes the instance of a Pod that is gone, as
// workload-manager does: a non-terminal state becomes COMPLETED, and a
// recorded end is kept.
const closeInstanceSQL = `
	UPDATE workload_instances
	SET state = 'COMPLETED', end_time = COALESCE(end_time, $2, NOW()), updated_at = NOW()
	WHERE infra_type = 'kubernetes' AND instance_id = $1
	  AND state IN ('RUNNING', 'PENDING', 'COMPLETING')`

// closeMissingSQL closes the open instances of SaFE Pods that no longer exist.
// Only rows that carry the workload id label are SaFE Pods this informer
// watches; rows written in the last two minutes are left for their event.
const closeMissingSQL = `
	UPDATE workload_instances
	SET state = 'COMPLETED', end_time = COALESCE(end_time, NOW()), updated_at = NOW()
	WHERE infra_type = 'kubernetes'
	  AND state IN ('RUNNING', 'PENDING', 'COMPLETING')
	  AND labels ? 'primus-safe.workload.id'
	  AND updated_at < NOW() - INTERVAL '2 minutes'
	  AND NOT (instance_id = ANY($1))`

// Write records d in one transaction and returns the parent chain of its SaFE
// workload as stored, the workload first. It fills d.Workload.UID when the
// Pod named its workload only by name and the name was found.
func (s *Store) Write(ctx context.Context, d *Derived) ([]AncestorRow, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if d.Workload.UID == "" && d.Workload.Name != "" {
		var uid string
		err := tx.QueryRowContext(ctx, workloadByNameSQL, d.Workload.Name, d.Workload.Workspace).Scan(&uid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("find workload %s: %w", d.Workload.Name, err)
		}
		d.Workload.UID = uid
	}

	var chain []AncestorRow
	root := ""
	if d.Workload.UID != "" {
		w := d.Workload
		if _, err := tx.ExecContext(ctx, upsertSafeWorkloadSQL, w.UID, w.Kind, w.Name, w.Workspace, w.User); err != nil {
			return nil, fmt.Errorf("upsert workload %s: %w", w.UID, err)
		}
		if chain, err = readChain(ctx, tx, w.UID); err != nil {
			return nil, fmt.Errorf("read the parents of workload %s: %w", w.UID, err)
		}
		root = w.UID
		if len(chain) > 0 {
			root = chain[len(chain)-1].UID
		}
	} else if n := len(d.Owners); n > 0 {
		root = d.Owners[n-1].UID
	}

	refs := make([]string, 0, len(d.Owners)+len(chain))
	for i, o := range d.Owners {
		parent := d.Workload.UID
		if i+1 < len(d.Owners) {
			parent = d.Owners[i+1].UID
		}
		if _, err := tx.ExecContext(ctx, upsertOwnerSQL, o.UID, o.Kind, o.Name, d.Instance.Namespace,
			parent, root, d.Workload.User, jsonOrNil(o.Labels), jsonOrNil(o.Annotations)); err != nil {
			return nil, fmt.Errorf("upsert owner %s %s: %w", o.Kind, o.Name, err)
		}
		refs = append(refs, o.UID)
	}
	for _, a := range chain {
		refs = append(refs, a.UID)
	}

	in := d.Instance
	if _, err := tx.ExecContext(ctx, upsertInstanceSQL, in.UID, in.Name, nullString(in.Namespace), nullString(in.Kind),
		nullString(in.ParentID), nullString(in.User), nullString(in.Image), in.State, nullString(in.Node), in.GPUs,
		nullString(in.Command), in.StartTime, in.EndTime, nullInt32(in.ExitCode), jsonOrNil(in.Labels),
		jsonOrNil(in.Annotations), nullString(in.IP), nullTime(in.CreatedAt), containersJSON(in.Containers),
		podStatusJSON(in.Status), waitingJSON(in.Waiting)); err != nil {
		return nil, fmt.Errorf("upsert instance %s: %w", in.UID, err)
	}
	if len(refs) > 0 {
		if _, err := tx.ExecContext(ctx, upsertReferencesSQL, in.UID, pq.Array(refs)); err != nil {
			return nil, fmt.Errorf("link instance %s: %w", in.UID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return chain, nil
}

func readChain(ctx context.Context, tx *sql.Tx, uid string) ([]AncestorRow, error) {
	rows, err := tx.QueryContext(ctx, safeChainSQL, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AncestorRow
	for rows.Next() {
		var a AncestorRow
		if err := rows.Scan(&a.UID, &a.Name, &a.Namespace, &a.User, &a.Kind); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Close closes the instance of the Pod podUID, which is gone, at end when it
// is known.
func (s *Store) Close(ctx context.Context, podUID string, end time.Time) error {
	_, err := s.db.ExecContext(ctx, closeInstanceSQL, podUID, nullTime(end))
	return err
}

// CloseMissing closes the open instances of SaFE Pods whose uid is not in
// live, and returns how many it closed.
func (s *Store) CloseMissing(ctx context.Context, live []string) (int64, error) {
	if live == nil {
		live = []string{}
	}
	res, err := s.db.ExecContext(ctx, closeMissingSQL, pq.Array(live))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func jsonOrNil(m map[string]string) interface{} {
	if m == nil {
		return nil
	}
	// A map of strings always encodes.
	b, _ := json.Marshal(m)
	return string(b)
}

// containersJSON is cs as workload_instances.containers keeps it, NULL when
// the Pod has no containers.
func containersJSON(cs []Container) interface{} {
	if len(cs) == 0 {
		return nil
	}
	// Strings, numbers and times always encode.
	b, _ := json.Marshal(cs)
	return string(b)
}

// podStatusJSON is s as workload_instances.pod_status keeps it, NULL when the
// Pod says nothing of its own.
func podStatusJSON(s *PodStatus) interface{} {
	if s == nil {
		return nil
	}
	// Strings, numbers and times always encode.
	b, _ := json.Marshal(s)
	return string(b)
}

func waitingJSON(w *Waiting) interface{} {
	if w == nil {
		return nil
	}
	b, _ := json.Marshal(w)
	return string(b)
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func nullInt32(v *int32) sql.NullInt32 {
	if v == nil {
		return sql.NullInt32{}
	}
	return sql.NullInt32{Int32: *v, Valid: true}
}

func nullTime(t time.Time) sql.NullTime {
	return sql.NullTime{Time: t, Valid: !t.IsZero()}
}

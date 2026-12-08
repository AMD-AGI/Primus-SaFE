/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package devices

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Mount is one data-bearing filesystem observed on a node, as reported by
// device-exporter.
type Mount struct {
	NodeName    string
	MountPoint  string
	Identity    string
	Kind        string
	FSType      string
	Source      string
	Options     string
	ReadOnly    bool
	Responsive  bool
	TotalBytes  int64
	UsedBytes   int64
	AvailBytes  int64
	InodesTotal int64
	InodesUsed  int64
}

// volumeRefreshInterval is how stale a volume's capacity reading must be before
// a reporting node rewrites it.
//
// Deduplication puts every node that mounts a shared export onto one row, which
// is the point -- and it also means all of them contend for that row. On this
// fleet three NFS exports are mounted by 171 nodes each, so an unconditional
// refresh turns one reporting cycle into 171 serialised updates of the same
// three rows, and the row lock is what the next node waits on. Measured on the
// live cluster that produced a quarter of mount reports failing outright and
// starved the connection pool badly enough to take device reporting down with
// it. One node's reading is as good as another's, so a refresh only happens
// when the stored reading has actually aged out.
const volumeRefreshInterval = 5 * time.Minute

// UpsertMounts persists a node's full mount snapshot.
//
// It writes two tables. storage_volume is deduplicated across the fleet by
// identity, so one NFS export mounted on two hundred nodes converges to a
// single row that any of those nodes may refresh. storage_mount records the
// per-node view and is authoritative for this node only.
//
// The two writes are deliberately separate transactions. The volume row is the
// contended one, and holding its lock across the mount upsert and prune would
// make every other node wait out this node's entire snapshot rather than a
// single statement.
//
// Each write is one statement over unnested arrays rather than a loop of
// prepared-statement executions. A per-row round-trip holds its transaction
// open for the whole batch, and that is what exhausted the connection pool once
// device reporting doubled; a fleet-wide mount snapshot is the same shape of
// workload.
func (s *Store) UpsertMounts(ctx context.Context, nodeName string, mounts []Mount) (int, error) {
	if strings.TrimSpace(nodeName) == "" {
		return 0, nil
	}
	if len(mounts) == 0 {
		// A node with no readable mounts reports nothing rather than an empty
		// snapshot, so reaching here with an empty batch means there is nothing
		// to say -- not that every filesystem vanished. Deleting on an empty
		// batch would wipe a node's inventory on a transient read failure.
		return 0, nil
	}

	identities := make([]string, 0, len(mounts))
	kinds := make([]string, 0, len(mounts))
	fsTypes := make([]string, 0, len(mounts))
	sources := make([]string, 0, len(mounts))
	mountPoints := make([]string, 0, len(mounts))
	options := make([]string, 0, len(mounts))
	readOnly := make([]bool, 0, len(mounts))
	responsive := make([]bool, 0, len(mounts))
	totals := make([]int64, 0, len(mounts))
	useds := make([]int64, 0, len(mounts))
	avails := make([]int64, 0, len(mounts))
	inodeTotals := make([]int64, 0, len(mounts))
	inodeUseds := make([]int64, 0, len(mounts))

	for _, m := range mounts {
		if m.Identity == "" || m.MountPoint == "" {
			continue
		}
		identities = append(identities, m.Identity)
		kinds = append(kinds, m.Kind)
		fsTypes = append(fsTypes, m.FSType)
		sources = append(sources, m.Source)
		mountPoints = append(mountPoints, m.MountPoint)
		options = append(options, m.Options)
		readOnly = append(readOnly, m.ReadOnly)
		responsive = append(responsive, m.Responsive)
		totals = append(totals, m.TotalBytes)
		useds = append(useds, m.UsedBytes)
		avails = append(avails, m.AvailBytes)
		inodeTotals = append(inodeTotals, m.InodesTotal)
		inodeUseds = append(inodeUseds, m.InodesUsed)
	}
	if len(identities) == 0 {
		return 0, nil
	}

	// capacity_at carries double duty: it is both the sample time and the marker
	// for "this observation actually had a reading". An unresponsive probe leaves
	// it NULL, and the update below then keeps whatever capacity was last known
	// instead of overwriting a real number with a zero that reads like an empty
	// disk. DISTINCT ON collapses duplicates inside the batch -- a node can mount
	// one export at two paths -- because ON CONFLICT cannot touch the same row
	// twice in one statement, and a responsive sample is preferred when both
	// exist for the same volume.
	const volumeQ = `
INSERT INTO storage_volume (identity, kind, fs_type, source,
                            total_bytes, used_bytes, avail_bytes, inodes_total, inodes_used,
                            capacity_at, first_seen, last_seen, updated_at)
SELECT DISTINCT ON (v.identity)
       v.identity, v.kind, v.fs_type, v.source,
       CASE WHEN v.responsive THEN v.total_bytes  END,
       CASE WHEN v.responsive THEN v.used_bytes   END,
       CASE WHEN v.responsive THEN v.avail_bytes  END,
       CASE WHEN v.responsive THEN v.inodes_total END,
       CASE WHEN v.responsive THEN v.inodes_used  END,
       CASE WHEN v.responsive THEN NOW()          END,
       NOW(), NOW(), NOW()
FROM unnest($1::text[], $2::text[], $3::text[], $4::text[],
            $5::bigint[], $6::bigint[], $7::bigint[], $8::bigint[], $9::bigint[], $10::bool[])
     AS v(identity, kind, fs_type, source,
          total_bytes, used_bytes, avail_bytes, inodes_total, inodes_used, responsive)
ORDER BY v.identity, v.responsive DESC
ON CONFLICT (identity) DO UPDATE SET
  kind         = EXCLUDED.kind,
  fs_type      = EXCLUDED.fs_type,
  source       = EXCLUDED.source,
  total_bytes  = COALESCE(EXCLUDED.total_bytes,  storage_volume.total_bytes),
  used_bytes   = COALESCE(EXCLUDED.used_bytes,   storage_volume.used_bytes),
  avail_bytes  = COALESCE(EXCLUDED.avail_bytes,  storage_volume.avail_bytes),
  inodes_total = COALESCE(EXCLUDED.inodes_total, storage_volume.inodes_total),
  inodes_used  = COALESCE(EXCLUDED.inodes_used,  storage_volume.inodes_used),
  capacity_at  = COALESCE(EXCLUDED.capacity_at,  storage_volume.capacity_at),
  last_seen    = NOW(),
  updated_at   = NOW()
WHERE storage_volume.capacity_at IS NULL
   OR storage_volume.capacity_at < NOW() - make_interval(secs => $11)
   OR storage_volume.kind    IS DISTINCT FROM EXCLUDED.kind
   OR storage_volume.fs_type IS DISTINCT FROM EXCLUDED.fs_type
   OR storage_volume.source  IS DISTINCT FROM EXCLUDED.source`

	if _, err := s.db.ExecContext(ctx, volumeQ,
		pq.Array(identities), pq.Array(kinds), pq.Array(fsTypes), pq.Array(sources),
		pq.Array(totals), pq.Array(useds), pq.Array(avails),
		pq.Array(inodeTotals), pq.Array(inodeUseds), pq.Array(responsive),
		volumeRefreshInterval.Seconds(),
	); err != nil {
		return 0, fmt.Errorf("upsert storage_volume: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	const mountQ = `
INSERT INTO storage_mount (node_name, mount_point, volume_id, fs_type, source, options,
                           read_only, responsive, first_seen, last_seen, updated_at)
SELECT DISTINCT ON (m.mount_point)
       $1, m.mount_point, sv.id, m.fs_type, m.source, m.options,
       m.read_only, m.responsive, NOW(), NOW(), NOW()
FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::bool[], $8::bool[])
     AS m(mount_point, identity, fs_type, source, options, read_only, responsive)
JOIN storage_volume sv ON sv.identity = m.identity
ORDER BY m.mount_point
ON CONFLICT (node_name, mount_point) DO UPDATE SET
  volume_id  = EXCLUDED.volume_id,
  fs_type    = EXCLUDED.fs_type,
  source     = EXCLUDED.source,
  options    = EXCLUDED.options,
  read_only  = EXCLUDED.read_only,
  responsive = EXCLUDED.responsive,
  last_seen  = NOW(),
  updated_at = NOW()`

	res, err := tx.ExecContext(ctx, mountQ, nodeName,
		pq.Array(mountPoints), pq.Array(identities), pq.Array(fsTypes),
		pq.Array(sources), pq.Array(options), pq.Array(readOnly), pq.Array(responsive),
	)
	if err != nil {
		return 0, fmt.Errorf("upsert storage_mount: %w", err)
	}
	accepted, _ := res.RowsAffected()

	// The snapshot is complete for this node, so anything it no longer reports is
	// genuinely unmounted and is removed rather than left to age out. Scoping the
	// delete to the reporting node is what keeps this safe: a node that stops
	// reporting entirely never reaches here, and its rows stay put and go stale
	// through last_seen.
	const pruneQ = `DELETE FROM storage_mount WHERE node_name = $1 AND mount_point <> ALL($2::text[])`
	if _, err := tx.ExecContext(ctx, pruneQ, nodeName, pq.Array(mountPoints)); err != nil {
		return 0, fmt.Errorf("prune storage_mount: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mounts: %w", err)
	}
	return int(accepted), nil
}

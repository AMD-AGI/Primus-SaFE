/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package topology builds the Savior subject_relation dependency graph (P1a) by
// deterministically deriving typed-uid edges from the existing device /
// workload_instance_device / workload_instance_reference tables. The graph feeds topology-aware
// fault aggregation and triage in fault-manager. It writes no new source of
// truth: it only projects already-reconciled inventory into an edge table.
package topology

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// upsertBatchSize is how many edges go into one multi-row INSERT. The derived
// edge set is the whole inventory (one edge per device, per active workload_instance_device
// binding, per workload instance), so a fleet produces tens of thousands of
// edges and a statement per edge would spend the cycle on round-trips inside a
// single transaction. Batching keeps that bounded; the size stays well under
// PostgreSQL's parameter limit at four parameters per edge.
const upsertBatchSize = 500

// Entity uid convention (matches telemetry-gateway alert entity labels):
//
//	node:<node>  gpu:<node>/<gpu_id>  rdma:<node>/<rdma_dev>
//	pod:<pod_uid>  workload:<uid>
func nodeUID(node string) string       { return "node:" + node }
func gpuUID(node, gpuID string) string { return "gpu:" + node + "/" + gpuID }
func rdmaUID(node, dev string) string  { return "rdma:" + node + "/" + dev }
func podUID(uid string) string         { return "pod:" + uid }
func workloadUID(uid string) string    { return "workload:" + uid }

// edge is a directed dependency edge: from (consumer/dependent) -> to (provider/
// host). Blast radius is the reverse traversal of `to`.
type edge struct {
	from   string
	to     string
	rel    string // on_node | uses | has_instance
	source string // device | workload_instance_device | workload_instance_reference
}

// Builder periodically rebuilds subject_relation from inventory tables.
type Builder struct {
	db       *sql.DB
	interval time.Duration
}

// NewBuilder constructs the topology edge builder.
func NewBuilder(db *sql.DB, interval time.Duration) *Builder {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	return &Builder{db: db, interval: interval}
}

// Start runs the rebuild loop until the context is cancelled.
func (b *Builder) Start(ctx context.Context) {
	klog.Infof("[topology] subject_relation builder started: interval=%s", b.interval)
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()
	if err := b.rebuild(ctx); err != nil {
		klog.V(1).Infof("[topology] initial rebuild: %v", err)
	}
	for {
		select {
		case <-ctx.Done():
			klog.Info("[topology] builder stopped")
			return
		case <-ticker.C:
			if err := b.rebuild(ctx); err != nil {
				klog.V(1).Infof("[topology] rebuild: %v", err)
			}
		}
	}
}

// rebuild collects the current edge set from inventory, upserts it, then prunes
// edges not observed this cycle (so disappeared bindings age out).
func (b *Builder) rebuild(ctx context.Context) error {
	var cutoff time.Time
	if err := b.db.QueryRowContext(ctx, `SELECT NOW()`).Scan(&cutoff); err != nil {
		return fmt.Errorf("read cutoff: %w", err)
	}

	edges := map[string]edge{}
	add := func(e edge) {
		if e.from == "" || e.to == "" {
			return
		}
		edges[e.from+"|"+e.to+"|"+e.rel] = e
	}

	// A failed collector leaves its edges unrefreshed, so pruning would delete them; the cycle then
	// upserts what it has and skips the prune.
	complete := true
	if err := b.collectDeviceEdges(ctx, add); err != nil {
		klog.Warningf("[topology] device edges: %v", err)
		complete = false
	}
	if err := b.collectPodDeviceEdges(ctx, add); err != nil {
		klog.Warningf("[topology] workload_instance_device edges: %v", err)
		complete = false
	}
	if err := b.collectWorkloadEdges(ctx, add); err != nil {
		klog.Warningf("[topology] workload edges: %v", err)
		complete = false
	}

	if len(edges) == 0 {
		klog.V(2).Info("[topology] no edges derived this cycle; skipping prune")
		return nil
	}

	upserted, err := b.upsert(ctx, edges)
	if err != nil {
		return fmt.Errorf("upsert edges: %w", err)
	}
	if !complete {
		klog.Warningf("[topology] upserted %d edges; prune skipped because a collector failed", upserted)
		return nil
	}
	pruned, err := b.prune(ctx, cutoff)
	if err != nil {
		klog.V(1).Infof("[topology] prune: %v", err)
	}
	klog.V(1).Infof("[topology] rebuilt subject_relation: %d edges upserted, %d pruned", upserted, pruned)
	return nil
}

// collectDeviceEdges derives gpu/rdma -on_node-> node edges from the device
// inventory (device_type + attributes.index / attributes.ifname).
func (b *Builder) collectDeviceEdges(ctx context.Context, add func(edge)) error {
	rows, err := b.db.QueryContext(ctx, `
		SELECT node_name, device_type,
		       COALESCE(attributes->>'index',''), COALESCE(attributes->>'ifname','')
		FROM device
		WHERE device_type IN ('gpu','rdma')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var node, dtype, gpuIdx, ifname string
		if err := rows.Scan(&node, &dtype, &gpuIdx, &ifname); err != nil {
			continue
		}
		if node == "" {
			continue
		}
		switch dtype {
		case "gpu":
			if gpuIdx != "" {
				add(edge{from: gpuUID(node, gpuIdx), to: nodeUID(node), rel: "on_node", source: "device"})
			}
		case "rdma":
			if ifname != "" {
				add(edge{from: rdmaUID(node, ifname), to: nodeUID(node), rel: "on_node", source: "device"})
			}
		}
	}
	return rows.Err()
}

// collectPodDeviceEdges derives pod -uses-> gpu/rdma and pod -on_node-> node
// edges from the active workload_instance_device bindings joined to the device inventory.
func (b *Builder) collectPodDeviceEdges(ctx context.Context, add func(edge)) error {
	rows, err := b.db.QueryContext(ctx, `
		SELECT pd.instance_id, pd.node_name, d.device_type,
		       COALESCE(d.attributes->>'index',''), COALESCE(d.attributes->>'ifname','')
		FROM workload_instance_device pd
		JOIN device d ON pd.device_id = d.id
		WHERE pd.end_at IS NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pod, node, dtype, gpuIdx, ifname string
		if err := rows.Scan(&pod, &node, &dtype, &gpuIdx, &ifname); err != nil {
			continue
		}
		if pod == "" {
			continue
		}
		if node != "" {
			add(edge{from: podUID(pod), to: nodeUID(node), rel: "on_node", source: "workload_instance_device"})
		}
		switch dtype {
		case "gpu":
			if node != "" && gpuIdx != "" {
				add(edge{from: podUID(pod), to: gpuUID(node, gpuIdx), rel: "uses", source: "workload_instance_device"})
			}
		case "rdma":
			if node != "" && ifname != "" {
				add(edge{from: podUID(pod), to: rdmaUID(node, ifname), rel: "uses", source: "workload_instance_device"})
			}
		}
	}
	return rows.Err()
}

// collectWorkloadEdges derives workload -has_instance-> pod edges from the
// instance->workload reference table (k8s pods).
func (b *Builder) collectWorkloadEdges(ctx context.Context, add func(edge)) error {
	// Restricted to instances that are still live. The reference rows outlive
	// the pod (they are the ancestry record), so an unfiltered read would put
	// every pod that ever ran into the graph.
	rows, err := b.db.QueryContext(ctx, `
		SELECT r.workload_uid, r.instance_id
		FROM workload_instance_reference r
		JOIN workload_instances wi
		  ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE r.infra_type = 'kubernetes'
		  AND wi.state IN ('RUNNING', 'PENDING')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var wl, inst string
		if err := rows.Scan(&wl, &inst); err != nil {
			continue
		}
		if wl == "" || inst == "" {
			continue
		}
		add(edge{from: workloadUID(wl), to: podUID(inst), rel: "has_instance", source: "workload_instance_reference"})
	}
	return rows.Err()
}

func (b *Builder) upsert(ctx context.Context, edges map[string]edge) (int, error) {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	n := 0
	batch := make([]edge, 0, upsertBatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var sb strings.Builder
		sb.WriteString(`INSERT INTO subject_relation ` +
			`(from_uid, to_uid, relation_type, source, observed_at, updated_at) VALUES `)
		args := make([]any, 0, len(batch)*4)
		for i, e := range batch {
			if i > 0 {
				sb.WriteString(",")
			}
			p := i * 4
			fmt.Fprintf(&sb, "($%d,$%d,$%d,$%d,NOW(),NOW())", p+1, p+2, p+3, p+4)
			args = append(args, e.from, e.to, e.rel, e.source)
		}
		// Safe against "cannot affect row a second time": edges is keyed by
		// from|to|rel, so the conflict target is unique within a batch.
		sb.WriteString(` ON CONFLICT (from_uid, to_uid, relation_type) ` +
			`DO UPDATE SET source = EXCLUDED.source, updated_at = NOW()`)
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
		n += len(batch)
		batch = batch[:0]
		return nil
	}

	for _, e := range edges {
		batch = append(batch, e)
		if len(batch) >= upsertBatchSize {
			if err := flush(); err != nil {
				return n, err
			}
		}
	}
	if err := flush(); err != nil {
		return n, err
	}
	return n, tx.Commit()
}

// prune deletes builder-derived edges that were not observed this cycle
// (updated_at older than the cycle start), so stale bindings age out. It only
// touches sources this builder manages (device / workload_instance_device /
// workload_instance_reference, plus the workload_pods tag those instance edges
// used to carry, so edges written before the rename still age out);
// edges from other sources — notably LLM-completed edges (source='llm') that the
// builder never re-writes — are preserved, otherwise "complete the edge and
// persist it" would be undone on the next rebuild.
func (b *Builder) prune(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := b.db.ExecContext(ctx,
		`DELETE FROM subject_relation
		 WHERE updated_at < $1
		   AND source IN ('device','workload_instance_device','workload_instance_reference',
		                  'pod_device','workload_pods')`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

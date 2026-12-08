/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package devices persists the device inventory and pod->device bindings pushed
// by device-exporter into the `device` / `workload_instance_device` tables (ADR 0003 D5).
package devices

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"k8s.io/klog/v2"
)

// Device is the persistence-layer view of a physical device fact.
type Device struct {
	NodeName   string
	DeviceType string
	Address    string
	Serial     string
	UUID       string
	Model      string
	Vendor     string
	NUMANode   int
	Attributes map[string]string
}

// PodDevice is the persistence-layer view of a pod->device binding.
type PodDevice struct {
	PodUID      string
	ContainerID string
	NodeName    string
	DeviceType  string
	Address     string
}

// Container is the persistence-layer view of a Slurm/Spur Docker container plus
// the physical GPU addresses its processes occupy.
type Container struct {
	ContainerID string
	NodeName    string
	Name        string
	Image       string
	State       string
	PID         int64
	JobID       string
	GPU         bool
	Addresses   []string
	InspectJSON string
}

// SpurJob is the persistence-layer view of a node's on-disk spur launch
// scripts for a job (/var/spool/spur/job<ID>/).
type SpurJob struct {
	NodeName   string
	JobID      string
	SpurJobSh  string
	SpurNsSh   string
	SpoolMtime int64
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// UpdateNodeAddress records the reachable scrape IP a node's device-exporter
// self-reports, so the http_sd endpoint can build routable vmagent targets.
// The row is created by the plane watcher; if it is not present yet this is a
// no-op (the address arrives again on the next report cycle).
func (s *Store) UpdateNodeAddress(ctx context.Context, nodeName, address string) error {
	if nodeName == "" || address == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE nodes SET address = $2, updated_at = now() WHERE node_name = $1`,
		nodeName, address)
	if err != nil {
		return fmt.Errorf("update node address: %w", err)
	}
	return nil
}

// UpsertDevices reconciles the device inventory for a node. A device type is
// reconciled only when the snapshot contains at least one device of that type,
// and missing rows receive a grace period so a transient partial collector
// result cannot immediately deactivate healthy hardware.
func (s *Store) UpsertDevices(ctx context.Context, nodeName string, devices []Device) (int, error) {
	if len(devices) == 0 {
		return 0, nil
	}
	if nodeName == "" {
		for _, device := range devices {
			if device.NodeName != "" {
				nodeName = device.NodeName
				break
			}
		}
	}
	if nodeName == "" {
		return 0, fmt.Errorf("device inventory node name is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	const q = `
INSERT INTO device (node_name, device_type, address, serial, uuid, model, vendor, numa_node, attributes, status, first_seen, last_seen, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, 'active', NOW(), NOW(), NOW())
ON CONFLICT (node_name, device_type, address) DO UPDATE SET
  serial     = EXCLUDED.serial,
  uuid       = EXCLUDED.uuid,
  model      = EXCLUDED.model,
  vendor     = EXCLUDED.vendor,
  numa_node  = EXCLUDED.numa_node,
  attributes = EXCLUDED.attributes,
  status     = 'active',
  last_seen  = NOW(),
  updated_at = NOW()`

	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return 0, fmt.Errorf("prepare device upsert: %w", err)
	}
	defer stmt.Close()

	accepted := 0
	addressesByType := make(map[string][]string)
	serialsByType := make(map[string][]string)
	for _, d := range devices {
		attrs, err := json.Marshal(d.Attributes)
		if err != nil {
			klog.Warningf("[devices] marshal attributes for %s/%s@%s: %v", d.NodeName, d.DeviceType, d.Address, err)
			attrs = []byte("{}")
		}
		if _, err := stmt.ExecContext(ctx,
			nodeName, d.DeviceType, d.Address, d.Serial, d.UUID, d.Model, d.Vendor, d.NUMANode, string(attrs),
		); err != nil {
			return accepted, fmt.Errorf("upsert device %s/%s@%s: %w", d.NodeName, d.DeviceType, d.Address, err)
		}
		addressesByType[d.DeviceType] = append(addressesByType[d.DeviceType], d.Address)
		if d.Serial != "" && d.Serial != "N/A" && d.Serial != "UNKNOWN" {
			serialsByType[d.DeviceType] = append(serialsByType[d.DeviceType], d.Serial)
		}
		accepted++
	}

	const deactivatePreviousLocation = `
UPDATE device SET status = 'inactive', updated_at = NOW()
WHERE node_name <> $1
  AND device_type = $2
  AND status = 'active'
  AND serial = ANY($3)`
	for deviceType, serials := range serialsByType {
		if _, err := tx.ExecContext(ctx, deactivatePreviousLocation, nodeName, deviceType, pq.Array(serials)); err != nil {
			return accepted, fmt.Errorf("deactivate relocated %s devices for %s: %w", deviceType, nodeName, err)
		}
	}

	const deactivateMissing = `
UPDATE device SET status = 'inactive', updated_at = NOW()
WHERE node_name = $1
  AND device_type = $2
  AND status = 'active'
  AND NOT (address = ANY($3))
  AND last_seen < NOW() - INTERVAL '5 minutes'`
	for deviceType, addresses := range addressesByType {
		if _, err := tx.ExecContext(ctx, deactivateMissing, nodeName, deviceType, pq.Array(addresses)); err != nil {
			return accepted, fmt.Errorf("deactivate missing %s devices on %s: %w", deviceType, nodeName, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return accepted, fmt.Errorf("commit device upsert: %w", err)
	}
	return accepted, nil
}

// ReconcilePodDevices makes the active workload_instance_device rows for a node match the
// snapshot: bindings present are upserted (and re-opened if previously closed),
// active bindings absent from the snapshot are closed (end_at = NOW()).
// device_id is resolved from (node_name, device_type, address); bindings whose
// device is unknown are skipped. opened counts the bindings that were not active before.
func (s *Store) ReconcilePodDevices(ctx context.Context, nodeName string, bindings []PodDevice) (accepted, opened, closed int, err error) {
	if strings.TrimSpace(nodeName) == "" {
		return 0, 0, 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	deviceIDs, err := loadDeviceIDs(ctx, tx, nodeName)
	if err != nil {
		return 0, 0, 0, err
	}
	active, err := loadActiveBindings(ctx, tx, nodeName)
	if err != nil {
		return 0, 0, 0, err
	}

	// The whole snapshot goes up as one statement. Every node in the fleet
	// reconciles on a short cycle, and a per-binding round-trip held a pooled
	// connection open for the length of the loop, which starved other nodes at
	// BeginTx until their deadline expired.
	//
	// DISTINCT ON is required rather than defensive: ON CONFLICT DO UPDATE
	// cannot touch the same row twice in one statement, so a snapshot naming a
	// pair twice would abort the whole reconcile.
	const upsert = `
INSERT INTO workload_instance_device (instance_id, container_id, node_name, device_id, address, start_at, end_at, updated_at)
SELECT DISTINCT ON (b.instance_id, b.device_id)
       b.instance_id, b.container_id, $3, b.device_id, b.address, NOW(), NULL, NOW()
FROM unnest($1::text[], $2::text[], $4::bigint[], $5::text[])
     AS b(instance_id, container_id, device_id, address)
ON CONFLICT (instance_id, device_id) DO UPDATE SET
  container_id = EXCLUDED.container_id,
  node_name    = EXCLUDED.node_name,
  address      = EXCLUDED.address,
  end_at       = NULL,
  updated_at   = NOW()`

	keepInstances := make([]string, 0, len(bindings))
	keepDevices := make([]int64, 0, len(bindings))
	containerIDs := make([]string, 0, len(bindings))
	addresses := make([]string, 0, len(bindings))
	for _, b := range bindings {
		devID, ok := deviceIDs[deviceKey(b.DeviceType, b.Address)]
		if !ok {
			klog.V(3).Infof("[devices] no device for binding pod=%s %s@%s on %s, skipping", b.PodUID, b.DeviceType, b.Address, nodeName)
			continue
		}
		if key := bindingKey(b.PodUID, devID); !active[key] {
			active[key] = true
			opened++
		}
		keepInstances = append(keepInstances, b.PodUID)
		keepDevices = append(keepDevices, devID)
		containerIDs = append(containerIDs, b.ContainerID)
		addresses = append(addresses, b.Address)
		accepted++
	}

	if accepted > 0 {
		if _, err := tx.ExecContext(ctx, upsert,
			pq.Array(keepInstances), pq.Array(containerIDs), nodeName, pq.Array(keepDevices), pq.Array(addresses),
		); err != nil {
			return accepted, 0, 0, fmt.Errorf("upsert workload_instance_device node=%s: %w", nodeName, err)
		}
	}

	closed, err = closeStaleBindings(ctx, tx, nodeName, keepInstances, keepDevices)
	if err != nil {
		return accepted, 0, 0, err
	}

	if err := tx.Commit(); err != nil {
		return accepted, opened, closed, fmt.Errorf("commit workload_instance_device reconcile: %w", err)
	}
	return accepted, opened, closed, nil
}

// ReconcileContainers makes the active container rows for a node match the
// snapshot: containers present are upserted (and re-opened if previously
// closed), active containers absent from the snapshot are closed (end_at set).
// changed counts the containers that were not active before or whose job, GPU flag or addresses
// differ, which is what the address map is built from.
func (s *Store) ReconcileContainers(ctx context.Context, nodeName string, containers []Container) (accepted, changed, closed int, err error) {
	if strings.TrimSpace(nodeName) == "" {
		return 0, 0, 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	active, err := loadActiveContainers(ctx, tx, nodeName)
	if err != nil {
		return 0, 0, 0, err
	}

	const upsert = `
INSERT INTO container (container_id, node_name, name, image, state, pid, job_id, gpu, addresses, inspect, start_at, end_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10::jsonb, NOW(), NULL, NOW())
ON CONFLICT (node_name, container_id) DO UPDATE SET
  name       = EXCLUDED.name,
  image      = EXCLUDED.image,
  state      = EXCLUDED.state,
  pid        = EXCLUDED.pid,
  job_id     = EXCLUDED.job_id,
  gpu        = EXCLUDED.gpu,
  addresses  = EXCLUDED.addresses,
  inspect    = EXCLUDED.inspect,
  end_at     = NULL,
  updated_at = NOW()`

	stmt, err := tx.PrepareContext(ctx, upsert)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("prepare container upsert: %w", err)
	}
	defer stmt.Close()

	keep := make([]string, 0, len(containers))
	for _, c := range containers {
		addrs, err := json.Marshal(c.Addresses)
		if err != nil {
			addrs = []byte("[]")
		}
		inspect := c.InspectJSON
		if inspect == "" {
			inspect = "null"
		}
		if _, err := stmt.ExecContext(ctx,
			c.ContainerID, nodeName, c.Name, c.Image, c.State, c.PID, c.JobID, c.GPU, string(addrs), inspect,
		); err != nil {
			return accepted, 0, 0, fmt.Errorf("upsert container %s on %s: %w", c.ContainerID, nodeName, err)
		}
		if prev, ok := active[c.ContainerID]; !ok || !prev.sameMapping(c) {
			changed++
		}
		keep = append(keep, c.ContainerID)
		accepted++
	}

	closed, err = closeStaleContainers(ctx, tx, nodeName, keep)
	if err != nil {
		return accepted, 0, 0, err
	}

	if err := tx.Commit(); err != nil {
		return accepted, changed, closed, fmt.Errorf("commit container reconcile: %w", err)
	}
	return accepted, changed, closed, nil
}

// closeStaleContainers closes active containers for the node whose container_id
// is not in keep. An empty keep closes all active containers for the node.
func closeStaleContainers(ctx context.Context, tx *sql.Tx, nodeName string, keep []string) (int, error) {
	var res sql.Result
	var err error
	if len(keep) == 0 {
		res, err = tx.ExecContext(ctx,
			`UPDATE container SET end_at = NOW(), updated_at = NOW() WHERE node_name = $1 AND end_at IS NULL`,
			nodeName)
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE container SET end_at = NOW(), updated_at = NOW()
			 WHERE node_name = $1 AND end_at IS NULL AND container_id <> ALL($2)`,
			nodeName, pq.Array(keep))
	}
	if err != nil {
		return 0, fmt.Errorf("close stale containers: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ReconcileSpurJobs makes the active spur_job rows for a node match the
// snapshot: jobs present are upserted (and re-opened if previously closed),
// active jobs absent from the snapshot are closed (end_at set).
func (s *Store) ReconcileSpurJobs(ctx context.Context, nodeName string, jobs []SpurJob) (accepted, closed int, err error) {
	if strings.TrimSpace(nodeName) == "" {
		return 0, 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit

	const upsert = `
INSERT INTO spur_job (node_name, job_id, spur_job_sh, spur_ns_sh, spool_mtime, start_at, end_at, updated_at)
VALUES ($1, $2, $3, $4, $5, NOW(), NULL, NOW())
ON CONFLICT (node_name, job_id) DO UPDATE SET
  spur_job_sh = EXCLUDED.spur_job_sh,
  spur_ns_sh  = EXCLUDED.spur_ns_sh,
  spool_mtime = EXCLUDED.spool_mtime,
  end_at      = NULL,
  updated_at  = NOW()`

	stmt, err := tx.PrepareContext(ctx, upsert)
	if err != nil {
		return 0, 0, fmt.Errorf("prepare spur_job upsert: %w", err)
	}
	defer stmt.Close()

	keep := make([]string, 0, len(jobs))
	for _, j := range jobs {
		var mtime interface{}
		if j.SpoolMtime > 0 {
			mtime = j.SpoolMtime
		}
		if _, err := stmt.ExecContext(ctx,
			nodeName, j.JobID, j.SpurJobSh, j.SpurNsSh, mtime,
		); err != nil {
			return accepted, 0, fmt.Errorf("upsert spur_job %s on %s: %w", j.JobID, nodeName, err)
		}
		keep = append(keep, j.JobID)
		accepted++
	}

	closed, err = closeStaleSpurJobs(ctx, tx, nodeName, keep)
	if err != nil {
		return accepted, 0, err
	}

	if err := tx.Commit(); err != nil {
		return accepted, closed, fmt.Errorf("commit spur_job reconcile: %w", err)
	}
	return accepted, closed, nil
}

// closeStaleSpurJobs closes active spur_job rows for the node whose job_id is
// not in keep. An empty keep closes all active spur_job rows for the node.
func closeStaleSpurJobs(ctx context.Context, tx *sql.Tx, nodeName string, keep []string) (int, error) {
	var res sql.Result
	var err error
	if len(keep) == 0 {
		res, err = tx.ExecContext(ctx,
			`UPDATE spur_job SET end_at = NOW(), updated_at = NOW() WHERE node_name = $1 AND end_at IS NULL`,
			nodeName)
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE spur_job SET end_at = NOW(), updated_at = NOW()
			 WHERE node_name = $1 AND end_at IS NULL AND job_id <> ALL($2)`,
			nodeName, pq.Array(keep))
	}
	if err != nil {
		return 0, fmt.Errorf("close stale spur_jobs: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// loadDeviceIDs returns a (device_type|address) -> device.id map for a node.
func loadDeviceIDs(ctx context.Context, tx *sql.Tx, nodeName string) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, device_type, address FROM device WHERE node_name = $1`, nodeName)
	if err != nil {
		return nil, fmt.Errorf("load device ids: %w", err)
	}
	defer rows.Close()

	result := map[string]int64{}
	for rows.Next() {
		var id int64
		var dtype, addr string
		if err := rows.Scan(&id, &dtype, &addr); err != nil {
			return nil, fmt.Errorf("scan device id: %w", err)
		}
		result[deviceKey(dtype, addr)] = id
	}
	return result, rows.Err()
}

// closeStaleBindings closes the node's active bindings that the snapshot no
// longer reports. An empty keep closes all active bindings for the node.
//
// keep is a set of (instance_id, device_id) pairs, not a set of devices. The
// snapshot is the full active-binding set for the node, so a binding is stale
// when that exact pair is missing from it -- the device being claimed by some
// other instance says nothing about this one. Matching on device_id alone left
// every binding on a still-claimed device open forever, which for RDMA (shared
// by every pod on the node, so never absent from a snapshot) meant they were
// never closed at all.
func closeStaleBindings(ctx context.Context, tx *sql.Tx, nodeName string, keepInstances []string, keepDevices []int64) (int, error) {
	var res sql.Result
	var err error
	if len(keepDevices) == 0 {
		res, err = tx.ExecContext(ctx,
			`UPDATE workload_instance_device SET end_at = NOW(), updated_at = NOW() WHERE node_name = $1 AND end_at IS NULL`,
			nodeName)
	} else {
		res, err = tx.ExecContext(ctx,
			`UPDATE workload_instance_device pd SET end_at = NOW(), updated_at = NOW()
			 WHERE pd.node_name = $1 AND pd.end_at IS NULL
			   AND NOT EXISTS (
			       SELECT 1 FROM unnest($2::text[], $3::bigint[]) AS k(instance_id, device_id)
			       WHERE k.instance_id = pd.instance_id AND k.device_id = pd.device_id)`,
			nodeName, pq.Array(keepInstances), pq.Array(keepDevices))
	}
	if err != nil {
		return 0, fmt.Errorf("close stale bindings: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func bindingKey(instanceID string, deviceID int64) string {
	return fmt.Sprintf("%s|%d", instanceID, deviceID)
}

// loadActiveBindings returns the node's open (instance, device) pairs.
func loadActiveBindings(ctx context.Context, tx *sql.Tx, nodeName string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT instance_id, device_id FROM workload_instance_device WHERE node_name = $1 AND end_at IS NULL`, nodeName)
	if err != nil {
		return nil, fmt.Errorf("load active bindings: %w", err)
	}
	defer rows.Close()
	active := map[string]bool{}
	for rows.Next() {
		var instanceID string
		var deviceID int64
		if err := rows.Scan(&instanceID, &deviceID); err != nil {
			return nil, fmt.Errorf("scan active binding: %w", err)
		}
		active[bindingKey(instanceID, deviceID)] = true
	}
	return active, rows.Err()
}

// containerMapping is what the workload cache reads from a container row.
type containerMapping struct {
	jobID     string
	gpu       bool
	addresses []string
}

func (m containerMapping) sameMapping(c Container) bool {
	if m.jobID != c.JobID || m.gpu != c.GPU || len(m.addresses) != len(c.Addresses) {
		return false
	}
	for i := range m.addresses {
		if m.addresses[i] != c.Addresses[i] {
			return false
		}
	}
	return true
}

// loadActiveContainers returns the node's open containers by id.
func loadActiveContainers(ctx context.Context, tx *sql.Tx, nodeName string) (map[string]containerMapping, error) {
	rows, err := tx.QueryContext(ctx, `SELECT container_id, COALESCE(job_id, ''), gpu, COALESCE(addresses, '[]'::jsonb)
		FROM container WHERE node_name = $1 AND end_at IS NULL`, nodeName)
	if err != nil {
		return nil, fmt.Errorf("load active containers: %w", err)
	}
	defer rows.Close()
	active := map[string]containerMapping{}
	for rows.Next() {
		var id string
		var m containerMapping
		var addrs []byte
		if err := rows.Scan(&id, &m.jobID, &m.gpu, &addrs); err != nil {
			return nil, fmt.Errorf("scan active container: %w", err)
		}
		_ = json.Unmarshal(addrs, &m.addresses)
		active[id] = m
	}
	return active, rows.Err()
}

func deviceKey(deviceType, address string) string {
	return deviceType + "|" + address
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package cache provides in-memory caches for mapping devices and pods
// to their owning workloads. Data is periodically refreshed from the
// workload_instances table managed by workload-manager.
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"k8s.io/klog/v2"
)

// WorkloadInfo holds the workload identity for relabel injection.
type WorkloadInfo struct {
	WorkloadName string
	WorkloadUID  string
	// AncestorUIDs are the UIDs of every ancestor workload (immediate parent up
	// to the root). Metrics are emitted once per ancestor so dashboards can
	// filter/roll up at any workload level. Empty for a root-only workload.
	AncestorUIDs []string
	User         string
	Namespace    string
	InfraType    string
	// Type is the workload kind (workload_instances.kind). For orchestrated
	// jobs this is the submit template kind (e.g. "hyperloom"); it is emitted
	// as the workload_type metric/log label.
	Type string
}

// addAncestor appends a unique, non-self ancestor workload UID.
func (w *WorkloadInfo) addAncestor(uid string) {
	if uid == "" || uid == w.WorkloadUID {
		return
	}
	for _, e := range w.AncestorUIDs {
		if e == uid {
			return
		}
	}
	w.AncestorUIDs = append(w.AncestorUIDs, uid)
}

// WorkloadCache maps pods, devices, and nodes to workloads.
// Thread-safe for concurrent reads from the metrics/logs handlers.
type WorkloadCache struct {
	db              *sql.DB
	refreshInterval time.Duration

	mu sync.RWMutex
	// K8s: podName -> WorkloadInfo (from workload_instances where infra_type=kubernetes)
	podWorkloadMap map[string]*WorkloadInfo
	// K8s: podUID -> WorkloadInfo
	podUIDWorkloadMap map[string]*WorkloadInfo
	// "nodeName|address" -> WorkloadInfo, from persisted workload_instance_device active rows
	// joined to pod -> workload. The metric-join anchor (ADR D8). A PCIe BDF is
	// only unique within a node, so the node must be part of the key: without it
	// every node's GPU at that BDF resolves to whichever workload wrote the key
	// last, smearing one workload across the whole cluster.
	addressWorkloadMap map[string]*WorkloadInfo
	// Slurm: "nodeName:gpuIndex" -> WorkloadInfo (no workload_instance_device for slurm)
	nodeDeviceWorkloadMap map[string]*WorkloadInfo
	// Slurm: "nodeName" -> []*WorkloadInfo (all workloads on a node)
	nodeWorkloadMap map[string][]*WorkloadInfo
	// Slurm/Spur: job id -> task WorkloadInfo. The task is the workload (owner)
	// row keyed by "<infra>:<job_id>"; its per-node instances give node/device
	// membership. Used to attribute a GPU container (which reports its slurm
	// job_id) to the owning workload.
	jobWorkloadMap map[string]*WorkloadInfo
	// bindingOverlay is the last refresh's Autopilot bindings, kept so a
	// partial reload can lay them over the maps it rebuilds.
	bindingOverlay bindingOverlay

	// bindings is nil unless EnableBindings was called.
	bindings *bindingSource

	// rebuildMu runs one rebuild at a time, full or address-only, so a slow one cannot swap in maps
	// built from an older snapshot than the ones it replaces.
	rebuildMu sync.Mutex

	// Address reload requests within reloadDelay of each other are served by one reload.
	reloadMu      sync.Mutex
	reloadPending bool
	reloadRunning bool
	reloadDelay   time.Duration
}

// NewWorkloadCache creates a new workload cache.
func NewWorkloadCache(db *sql.DB, refreshInterval time.Duration) *WorkloadCache {
	return &WorkloadCache{
		db:                    db,
		refreshInterval:       refreshInterval,
		reloadDelay:           time.Second,
		podWorkloadMap:        make(map[string]*WorkloadInfo),
		podUIDWorkloadMap:     make(map[string]*WorkloadInfo),
		addressWorkloadMap:    make(map[string]*WorkloadInfo),
		nodeDeviceWorkloadMap: make(map[string]*WorkloadInfo),
		nodeWorkloadMap:       make(map[string][]*WorkloadInfo),
		jobWorkloadMap:        make(map[string]*WorkloadInfo),
	}
}

// EnableBindings makes every refresh query Autopilot's GPU-to-pod binding and
// let it override the containerd-derived device attribution. A no-op when
// cfg.QueryURL is empty. Call before Start.
func (c *WorkloadCache) EnableBindings(cfg BindingConfig) {
	if cfg.QueryURL == "" {
		return
	}
	c.bindings = newBindingSource(cfg)
	klog.Infof("WorkloadCache GPU bindings enabled: metric=%s max_stale=%v", c.bindings.cfg.Metric, c.bindings.cfg.MaxStale)
}

// Start begins the periodic refresh loop. Blocks until ctx is cancelled.
func (c *WorkloadCache) Start(ctx context.Context) {
	klog.Infof("WorkloadCache started: refresh=%v", c.refreshInterval)

	c.refresh(ctx)

	ticker := time.NewTicker(c.refreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("WorkloadCache stopped")
			return
		case <-ticker.C:
			c.refresh(ctx)
		}
	}
}

// LookupByPodName returns the workload for a given pod name.
func (c *WorkloadCache) LookupByPodName(podName string) *WorkloadInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.podWorkloadMap[podName]
}

// LookupByPodUID returns the workload for a given pod UID.
func (c *WorkloadCache) LookupByPodUID(podUID string) *WorkloadInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.podUIDWorkloadMap[podUID]
}

// LookupByJobID returns the workload for a Slurm/Spur job id.
//
// This is the only index those clusters can be reached through: they have no
// pods, so podUIDWorkloadMap is empty there and a job id looked up against it
// always misses. The key is the job id on its own (parent_id, or instance_id
// when the instance is not an array task), which is what both the log records
// and the metric labels carry.
func (c *WorkloadCache) LookupByJobID(jobID string) *WorkloadInfo {
	if jobID == "" {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.jobWorkloadMap[jobID]
}

// AddressKey builds the addressWorkloadMap key. Exported so producers and
// consumers of the map cannot drift apart on the node-scoping convention.
func AddressKey(nodeName, address string) string { return nodeName + "|" + address }

// LookupByAddress returns the workload bound to a physical device address
// (PCIe BDF) on a specific node via persisted workload_instance_device. The primary K8s
// metric-join anchor. Returns nil when the node is unknown: attributing by BDF
// alone would match the same slot on every other node.
func (c *WorkloadCache) LookupByAddress(nodeName, address string) *WorkloadInfo {
	if nodeName == "" || address == "" {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.addressWorkloadMap[AddressKey(nodeName, address)]
}

// LookupByNodeDevice returns the workload using a specific GPU index on a node.
// Slurm only (slurm has no workload_instance_device); kept for the compat window.
func (c *WorkloadCache) LookupByNodeDevice(nodeName string, gpuID string) *WorkloadInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodeDeviceWorkloadMap[nodeName+":"+gpuID]
}

// LookupByNode returns all workloads running on a node.
func (c *WorkloadCache) LookupByNode(nodeName string) []*WorkloadInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodeWorkloadMap[nodeName]
}

// Stats returns cache statistics.
func (c *WorkloadCache) Stats() map[string]int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]int{
		"pod_workload":         len(c.podWorkloadMap),
		"pod_uid_workload":     len(c.podUIDWorkloadMap),
		"address_workload":     len(c.addressWorkloadMap),
		"node_device_workload": len(c.nodeDeviceWorkloadMap),
		"node_workload":        len(c.nodeWorkloadMap),
	}
}

// refresh rebuilds every map. When a query fails the previous maps stay: swapping in partial ones would
// strip the workload from every metric and log line until the next refresh.
func (c *WorkloadCache) refresh(ctx context.Context) {
	c.rebuildMu.Lock()
	defer c.rebuildMu.Unlock()
	start := time.Now()
	keep := func(what string, err error) {
		klog.Errorf("WorkloadCache refresh keeps the previous maps: %s: %v", what, err)
	}

	podMap := make(map[string]*WorkloadInfo)
	uidMap := make(map[string]*WorkloadInfo)
	nodeMap := make(map[string][]*WorkloadInfo)
	deviceMap := make(map[string]*WorkloadInfo)
	addressMap := make(map[string]*WorkloadInfo)
	jobMap := make(map[string]*WorkloadInfo)

	// workloadID → *WorkloadInfo for cross-referencing (K8s: pod uid).
	infoMap := make(map[string]*WorkloadInfo)

	count, err := c.loadK8sInstances(ctx, infoMap, uidMap, nodeMap)
	if err != nil {
		keep("kubernetes instances", err)
		return
	}
	tasks, err := c.loadSlurmTasks(ctx, jobMap, nodeMap, deviceMap)
	if err != nil {
		keep("slurm tasks", err)
		return
	}
	count += tasks
	if err := c.loadK8sPodMappings(ctx, infoMap, podMap, uidMap); err != nil {
		keep("pods", err)
		return
	}
	if err := c.loadAddressMappings(ctx, uidMap, addressMap); err != nil {
		keep("device bindings", err)
		return
	}
	if err := c.loadContainerMappings(ctx, jobMap, nodeMap, deviceMap, addressMap); err != nil {
		keep("containers", err)
		return
	}
	if err := c.loadAncestorReferences(ctx, uidMap); err != nil {
		keep("ancestor references", err)
		return
	}
	overlay, err := c.loadBindings(ctx, uidMap)
	if err != nil {
		keep("autopilot bindings", err)
		return
	}
	overlay.apply(addressMap, deviceMap)

	c.mu.Lock()
	c.podWorkloadMap = podMap
	c.podUIDWorkloadMap = uidMap
	c.nodeWorkloadMap = nodeMap
	c.nodeDeviceWorkloadMap = deviceMap
	c.addressWorkloadMap = addressMap
	c.jobWorkloadMap = jobMap
	c.bindingOverlay = overlay
	c.mu.Unlock()

	klog.V(2).Infof("WorkloadCache refreshed: %d workloads, pods=%d uids=%d nodes=%d slurm_devices=%d addresses=%d jobs=%d took=%v",
		count, len(podMap), len(uidMap), len(nodeMap), len(deviceMap), len(addressMap), len(jobMap), time.Since(start).Round(time.Millisecond))
}

// loadK8sInstances indexes active Kubernetes instances by their root workload.
func (c *WorkloadCache) loadK8sInstances(
	ctx context.Context,
	infoMap, uidMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
) (int, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT wi.instance_id, w.infra_type, COALESCE(w.name, ''),
		       COALESCE(w.namespace, ''), COALESCE(w.user_name, ''), w.uid,
		       COALESCE(wi.nodes, ''), COALESCE(w.kind, '')
		FROM workload w
		JOIN workload_instance_reference r ON r.workload_uid = w.uid
		JOIN workload_instances wi
		  ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)
		  AND w.deleted_at IS NULL
		  AND w.infra_type = 'kubernetes'
		  AND wi.state IN ('RUNNING', 'PENDING')
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		var instanceID, infraType, name, namespace, userName, workloadUID, nodes, kind string
		if err := rows.Scan(&instanceID, &infraType, &name, &namespace, &userName, &workloadUID, &nodes, &kind); err != nil {
			klog.V(2).Infof("WorkloadCache k8s row scan error: %v", err)
			continue
		}
		info := &WorkloadInfo{
			WorkloadName: name,
			WorkloadUID:  workloadUID,
			User:         userName,
			Namespace:    namespace,
			InfraType:    infraType,
			Type:         kind,
		}
		infoMap[instanceID] = info
		uidMap[instanceID] = info
		for _, node := range splitNodes(nodes) {
			nodeMap[node] = append(nodeMap[node], info)
		}
		count++
	}
	return count, rows.Err()
}

// loadSlurmTasks loads active Slurm/Spur workloads at TASK granularity: the
// workload (owner) row keyed by "<infra>:<job_id>" carries name/user/kind, and
// its per-node instances give node membership and the per-node GPU count. The
// job id (parent_id) indexes jobMap so a GPU container reporting its slurm
// job_id resolves to the owning task. Positional node:gpu_index fallbacks are
// seeded from the per-node instance GPU counts.
func (c *WorkloadCache) loadSlurmTasks(
	ctx context.Context,
	jobMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
	deviceMap map[string]*WorkloadInfo,
) (int, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT w.uid, w.infra_type, COALESCE(w.name,''), COALESCE(w.namespace,''),
		       COALESCE(w.user_name,''), COALESCE(w.kind,''),
		       COALESCE(NULLIF(wi.parent_id,''), wi.instance_id) AS job_id,
		       COALESCE(wi.nodes,''), COALESCE(wi.gpu_allocated, 0)
		FROM workload w
		JOIN workload_instance_reference r ON r.workload_uid = w.uid
		JOIN workload_instances wi
		  ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)
		  AND w.deleted_at IS NULL
		  AND w.infra_type IN ('slurm','spur')
		  AND wi.state IN ('RUNNING','PENDING')
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	seen := make(map[string]*WorkloadInfo) // task uid -> info (dedupe across node rows)
	for rows.Next() {
		var uid, infraType, name, namespace, userName, kind, jobID, nodes string
		var gpuAllocated int
		if err := rows.Scan(&uid, &infraType, &name, &namespace, &userName, &kind, &jobID, &nodes, &gpuAllocated); err != nil {
			klog.V(2).Infof("WorkloadCache slurm row scan error: %v", err)
			continue
		}
		info := seen[uid]
		if info == nil {
			info = &WorkloadInfo{
				WorkloadName: name,
				WorkloadUID:  uid,
				User:         userName,
				Namespace:    namespace,
				InfraType:    infraType,
				Type:         kind,
			}
			seen[uid] = info
		}
		if jobID != "" {
			jobMap[jobID] = info
		}
		for _, node := range splitNodes(nodes) {
			nodeMap[node] = append(nodeMap[node], info)
			gpus := gpuAllocated
			if gpus < 1 && gpuAllocated > 0 {
				gpus = 1
			}
			for i := 0; i < gpus; i++ {
				deviceMap[fmt.Sprintf("%s:%d", node, i)] = info
			}
		}
	}
	return len(seen), rows.Err()
}

// loadK8sPodMappings builds pod-name → workload and pod-uid → workload mappings
// for K8s workloads. A pod is an instance, so both keys come off the instance
// row: instance_id is the pod uid and name is the pod name. Device attribution
// no longer happens here: the positional node:gpu_id guess is replaced by
// address-anchored workload_instance_device (loadAddressMappings, ADR D8 R2 fix).
func (c *WorkloadCache) loadK8sPodMappings(
	ctx context.Context,
	infoMap map[string]*WorkloadInfo,
	podMap map[string]*WorkloadInfo,
	uidMap map[string]*WorkloadInfo,
) error {
	podRows, err := c.db.QueryContext(ctx, `
		SELECT instance_id, name
		FROM workload_instances
		WHERE infra_type = 'kubernetes' AND state IN ('RUNNING', 'PENDING')
	`)
	if err != nil {
		return err
	}
	defer podRows.Close()

	for podRows.Next() {
		var podUID, podName string
		if err := podRows.Scan(&podUID, &podName); err != nil {
			continue
		}
		info := infoMap[podUID]
		if info == nil || podName == "" {
			continue
		}
		podMap[podName] = info
		uidMap[podUID] = info
	}
	return podRows.Err()
}

// loadAddressMappings builds device-address → workload from persisted
// workload_instance_device active rows joined (in memory) to pod -> workload via uidMap.
// This is the authoritative, address-anchored metric-join source (ADR D8).
func (c *WorkloadCache) loadAddressMappings(
	ctx context.Context,
	uidMap map[string]*WorkloadInfo,
	addressMap map[string]*WorkloadInfo,
) error {
	rows, err := c.db.QueryContext(ctx, `
		SELECT instance_id, node_name, address
		FROM workload_instance_device
		WHERE end_at IS NULL
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var podUID, nodeName, address string
		if err := rows.Scan(&podUID, &nodeName, &address); err != nil {
			continue
		}
		if address == "" || nodeName == "" {
			continue
		}
		if info := uidMap[podUID]; info != nil {
			addressMap[AddressKey(nodeName, address)] = info
		}
	}
	return rows.Err()
}

// loadContainerMappings builds the AUTHORITATIVE Slurm/Spur device->workload
// mapping from the `container` table (device-exporter docker mode), replacing
// the positional node:gpu_index guess for any node that has container data.
//
// Each active GPU container carries the physical addresses (BDF) its processes
// occupy. We resolve the owning workload by:
//  1. container.job_id -> workload (spur job id == slurm instance_id), when set;
//  2. else the single Slurm workload on the node (no guess when ambiguous).
//
// Results feed the same address-anchored addressWorkloadMap that K8s uses
// (metric-join Strategy 1) plus the node:gpu_index map (Strategy 2 fallback).
func (c *WorkloadCache) loadContainerMappings(
	ctx context.Context,
	jobMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
	deviceMap map[string]*WorkloadInfo,
	addressMap map[string]*WorkloadInfo,
) error {
	// node|address -> gpu index (for the node:index Strategy-2 fallback).
	addrIndex, err := c.loadGPUIndex(ctx)
	if err != nil {
		return err
	}

	rows, err := c.db.QueryContext(ctx, `
		SELECT node_name, COALESCE(job_id, ''), COALESCE(addresses, '[]'::jsonb)
		FROM container
		WHERE end_at IS NULL AND gpu = TRUE
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	type ctr struct {
		node      string
		jobID     string
		addresses []string
	}
	var containers []ctr
	coveredNodes := map[string]struct{}{}

	for rows.Next() {
		var node, jobID string
		var addrJSON []byte
		if err := rows.Scan(&node, &jobID, &addrJSON); err != nil {
			continue
		}
		var addrs []string
		_ = json.Unmarshal(addrJSON, &addrs)
		if len(addrs) == 0 {
			continue
		}
		containers = append(containers, ctr{node: node, jobID: jobID, addresses: addrs})
		coveredNodes[node] = struct{}{}
	}

	if err := rows.Err(); err != nil {
		return err
	}

	// Drop the positional guess for nodes we now have authoritative data for.
	for key := range deviceMap {
		if i := strings.LastIndex(key, ":"); i > 0 {
			if _, ok := coveredNodes[key[:i]]; ok {
				delete(deviceMap, key)
			}
		}
	}

	for _, cc := range containers {
		info := c.resolveContainerWorkload(cc.jobID, cc.node, jobMap, nodeMap)
		if info == nil {
			continue
		}
		for _, addr := range cc.addresses {
			addressMap[AddressKey(cc.node, addr)] = info
			if idx := addrIndex[AddressKey(cc.node, addr)]; idx != "" {
				deviceMap[cc.node+":"+idx] = info
			}
		}
	}
	return nil
}

// resolveContainerWorkload maps a container to its owning workload: by spur job
// id when set, else the single Slurm workload on the node (nil when ambiguous).
func (c *WorkloadCache) resolveContainerWorkload(
	jobID, node string,
	jobMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
) *WorkloadInfo {
	if jobID != "" {
		if info := jobMap[jobID]; info != nil {
			return info
		}
	}
	var only *WorkloadInfo
	for _, w := range nodeMap[node] {
		if !isSlurmLike(w.InfraType) {
			continue
		}
		// A task has one entry per instance row on the node; only another task makes it ambiguous.
		if only != nil && w != only {
			return nil
		}
		only = w
	}
	return only
}

// isSlurmLike reports whether the infra type follows the Slurm container
// attribution path. Spur is a Slurm-compatible controller (docker-based, job id
// == instance_id, no CRI/workload_instance_device), so it is handled identically to slurm.
func isSlurmLike(infraType string) bool {
	return infraType == "slurm" || infraType == "spur"
}

// loadAncestorReferences reads workload_instance_reference and appends every
// ancestor workload UID onto the cached WorkloadInfo for that instance (pod
// UID). Populated by workload-manager; empty during the compat window.
func (c *WorkloadCache) loadAncestorReferences(ctx context.Context, uidMap map[string]*WorkloadInfo) error {
	// uidMap only holds live instances, so bound the scan to those rather than
	// shipping the whole table over and discarding most of it. Reference rows
	// outlive the pod, so the table grows with history.
	rows, err := c.db.QueryContext(ctx, `
		SELECT r.instance_id, r.workload_uid
		FROM workload_instance_reference r
		JOIN workload_instances wi
		  ON wi.infra_type = r.infra_type AND wi.instance_id = r.instance_id
		WHERE wi.state IN ('RUNNING', 'PENDING')
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var instanceID, workloadUID string
		if err := rows.Scan(&instanceID, &workloadUID); err != nil {
			continue
		}
		if info := uidMap[instanceID]; info != nil {
			info.addAncestor(workloadUID)
		}
	}
	return rows.Err()
}

// loadGPUIndex reads node|address -> GPU index for every known GPU.
func (c *WorkloadCache) loadGPUIndex(ctx context.Context) (map[string]string, error) {
	addrIndex := map[string]string{}
	rows, err := c.db.QueryContext(ctx, `
		SELECT node_name, address, COALESCE(attributes->>'index', '')
		FROM device WHERE device_type = 'gpu'
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var node, addr, idx string
		if err := rows.Scan(&node, &addr, &idx); err != nil {
			continue
		}
		addrIndex[AddressKey(node, addr)] = idx
	}
	return addrIndex, rows.Err()
}

// loadBindings queries the Autopilot bindings and resolves them to workloads.
// A binding naming a workload resolves through the workload table, which SaFE
// fills, so it works without any workload_instances row; one naming only a pod
// resolves through uidMap.
func (c *WorkloadCache) loadBindings(ctx context.Context, uidMap map[string]*WorkloadInfo) (bindingOverlay, error) {
	if c.bindings == nil {
		return bindingOverlay{}, nil
	}
	bindings := c.bindings.current(ctx)
	if len(bindings) == 0 {
		bindingEntries.Store(0)
		return bindingOverlay{}, nil
	}
	seen := map[string]bool{}
	var uids []string
	for _, b := range bindings {
		if b.workloadUID != "" && !seen[b.workloadUID] {
			seen[b.workloadUID] = true
			uids = append(uids, b.workloadUID)
		}
	}
	workloads, err := c.loadBindingWorkloads(ctx, uids)
	if err != nil {
		return bindingOverlay{}, err
	}
	index, err := c.loadGPUIndex(ctx)
	if err != nil {
		return bindingOverlay{}, err
	}
	overlay, used := buildBindingOverlay(bindings, workloads, uidMap, index)
	bindingEntries.Store(int64(used))
	return overlay, nil
}

// loadBindingWorkloads reads the live workloads named by bindings, keyed by
// the bound uid. Each is attributed to its root, like the Kubernetes
// instances, with the bound workload and its parent as ancestors.
func (c *WorkloadCache) loadBindingWorkloads(ctx context.Context, uids []string) (map[string]*WorkloadInfo, error) {
	out := map[string]*WorkloadInfo{}
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := c.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(NULLIF(w.root_uid, ''), w.uid), COALESCE(w.parent_uid, ''),
		       COALESCE(r.name, w.name, ''), COALESCE(r.namespace, w.namespace, ''),
		       COALESCE(r.user_name, w.user_name, ''), COALESCE(r.infra_type, w.infra_type),
		       COALESCE(r.kind, w.kind, '')
		FROM workload w
		LEFT JOIN workload r ON r.uid = NULLIF(w.root_uid, '') AND r.deleted_at IS NULL
		WHERE w.uid = ANY($1) AND w.deleted_at IS NULL
	`, pq.Array(uids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid, root, parent, name, namespace, user, infraType, kind string
		if err := rows.Scan(&uid, &root, &parent, &name, &namespace, &user, &infraType, &kind); err != nil {
			klog.V(2).Infof("WorkloadCache binding workload scan error: %v", err)
			continue
		}
		info := &WorkloadInfo{
			WorkloadName: name,
			WorkloadUID:  root,
			User:         user,
			Namespace:    namespace,
			InfraType:    infraType,
			Type:         kind,
		}
		info.addAncestor(uid)
		info.addAncestor(parent)
		out[uid] = info
	}
	return out, rows.Err()
}

// RequestAddressReload asks for an address reload without waiting for it. Requests that arrive while
// one is pending or running are served by one more reload after it, so a fleet of nodes pushing at
// once costs one reload at a time, not one per push.
func (c *WorkloadCache) RequestAddressReload() {
	c.reloadMu.Lock()
	c.reloadPending = true
	if c.reloadRunning {
		c.reloadMu.Unlock()
		return
	}
	c.reloadRunning = true
	c.reloadMu.Unlock()
	go c.runAddressReloads()
}

func (c *WorkloadCache) runAddressReloads() {
	for {
		time.Sleep(c.reloadDelay)
		c.reloadMu.Lock()
		if !c.reloadPending {
			c.reloadRunning = false
			c.reloadMu.Unlock()
			return
		}
		c.reloadPending = false
		c.reloadMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		c.ReloadAddressMappings(ctx)
		cancel()
	}
}

// ReloadAddressMappings rebuilds only the address -> workload map from
// workload_instance_device, reusing the current pod-uid -> workload snapshot. A failed query
// keeps the current maps.
func (c *WorkloadCache) ReloadAddressMappings(ctx context.Context) {
	c.rebuildMu.Lock()
	defer c.rebuildMu.Unlock()
	c.mu.RLock()
	uidMap := c.podUIDWorkloadMap
	nodeMap := c.nodeWorkloadMap
	jobMap := c.jobWorkloadMap
	overlay := c.bindingOverlay
	// Copy the positional device map so loadContainerMappings' edits below don't
	// mutate the map concurrent readers still hold.
	deviceMap := make(map[string]*WorkloadInfo, len(c.nodeDeviceWorkloadMap))
	for k, v := range c.nodeDeviceWorkloadMap {
		deviceMap[k] = v
	}
	c.mu.RUnlock()

	addressMap := make(map[string]*WorkloadInfo)
	if err := c.loadAddressMappings(ctx, uidMap, addressMap); err != nil {
		klog.Errorf("WorkloadCache address reload keeps the previous maps: device bindings: %v", err)
		return
	}
	// Slurm/Spur container-derived addresses (device-exporter docker mode) must
	// be rebuilt on this hook too; otherwise a container push wipes them until
	// the next full refresh, leaving addressWorkloadMap flapping to empty.
	if err := c.loadContainerMappings(ctx, jobMap, nodeMap, deviceMap, addressMap); err != nil {
		klog.Errorf("WorkloadCache address reload keeps the previous maps: containers: %v", err)
		return
	}
	overlay.apply(addressMap, deviceMap)

	c.mu.Lock()
	c.addressWorkloadMap = addressMap
	c.nodeDeviceWorkloadMap = deviceMap
	c.mu.Unlock()
}

// splitNodes expands Slurm compressed node notation and simple comma lists.
// e.g. "tus1-p8-g[6-9,37-43,55]" → ["tus1-p8-g6","tus1-p8-g7",...,"tus1-p8-g55"]
func splitNodes(nodes string) []string {
	if nodes == "" {
		return nil
	}

	var result []string
	for _, item := range splitTopLevel(nodes) {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, expandHostlist(item)...)
		}
	}
	return result
}

// splitTopLevel splits a Slurm hostlist at the commas outside brackets.
func splitTopLevel(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// expandHostlist expands one hostlist item, prefix[ranges]suffix, where the suffix may hold more bracket
// groups. A range keeps the zero padding of its bounds: node[08-10] is node08, node09, node10. An item
// that does not parse is returned as it is.
func expandHostlist(item string) []string {
	open := strings.Index(item, "[")
	if open < 0 {
		return []string{item}
	}
	end := strings.Index(item[open:], "]")
	if end < 0 {
		return []string{item}
	}
	end += open
	prefix, spec, rest := item[:open], item[open+1:end], item[end+1:]

	var heads []string
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		lo, hi, ok := strings.Cut(part, "-")
		if !ok {
			heads = append(heads, prefix+part)
			continue
		}
		from, err1 := strconv.Atoi(lo)
		to, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || to < from {
			return []string{item}
		}
		width := 0
		if len(lo) > 1 && lo[0] == '0' {
			width = len(lo)
		}
		for i := from; i <= to; i++ {
			heads = append(heads, fmt.Sprintf("%s%0*d", prefix, width, i))
		}
	}
	tails := expandHostlist(rest)
	var out []string
	for _, head := range heads {
		for _, tail := range tails {
			out = append(out, head+tail)
		}
	}
	return out
}

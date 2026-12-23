/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package cache provides in-memory caches for mapping devices and pods
// to their owning workloads. Kubernetes pods are indexed as their events
// arrive (SetPod); device reports reload the device bindings; the Autopilot
// bindings and Slurm/Spur jobs, which nothing reports, are polled; and a full
// reconcile against the database catches whatever an event missed.
package cache

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"k8s.io/klog/v2"
)

const (
	// DefaultReconcileInterval is how often the whole index is reread from the database while Pod
	// events keep it up to date in between.
	DefaultReconcileInterval = 5 * time.Minute
	// RefreshInterval is how often it is reread without Pod events, as it always was before them.
	RefreshInterval = 20 * time.Second
	// DefaultPollInterval is how often the Autopilot bindings and the Slurm/Spur jobs are reread. A
	// new Pod on a virtual-kubelet node is attributed through its binding, so this bounds how long
	// its GPU series go without a workload.
	DefaultPollInterval = 30 * time.Second
)

// WorkloadInfo holds the workload identity for relabel injection. A value is
// never changed once the cache holds it: a new identity replaces the pointer,
// so a caller may keep and read one after the lookup returns.
type WorkloadInfo struct {
	WorkloadName string
	WorkloadUID  string
	// WorkloadID is the SaFE id (primus-safe.workload.id) and Workspace the SaFE
	// workspace of a workload SaFE dispatched; both are empty for any other.
	// They are emitted as the workload_id and workspace labels.
	WorkloadID string
	Workspace  string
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

// addAncestor appends a unique, non-self ancestor workload UID. Only for a
// WorkloadInfo the cache does not hold yet.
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

// NewWorkloadInfo returns a WorkloadInfo with the given ancestors, without
// duplicates and without the workload itself.
func NewWorkloadInfo(info WorkloadInfo, ancestors ...string) *WorkloadInfo {
	out := info
	out.AncestorUIDs = nil
	for _, uid := range append(append([]string{}, info.AncestorUIDs...), ancestors...) {
		out.addAncestor(uid)
	}
	return &out
}

// podEntry is one Kubernetes pod of the index.
type podEntry struct {
	name  string
	nodes []string
	info  *WorkloadInfo
}

// podEvent is what the last event of a pod said: info is nil once the pod
// has ended or is gone.
type podEvent struct {
	podEntry
	at time.Time
}

// deviceRow is one active workload_instance_device row.
type deviceRow struct {
	podUID  string
	node    string
	address string
}

// containerRow is one active GPU container of the container table.
type containerRow struct {
	node      string
	jobID     string
	addresses []string
}

// slurmSource is the Slurm/Spur tasks of the last load.
type slurmSource struct {
	jobMap    map[string]*WorkloadInfo
	nodeMap   map[string][]*WorkloadInfo
	deviceMap map[string]*WorkloadInfo
}

// sources are what the published maps are built from. Each is replaced whole
// by the load that owns it and is otherwise only read.
type sources struct {
	// dbPods is the Kubernetes instances of the last full reconcile.
	dbPods map[string]podEntry
	// events is the pods as their events left them. They win over dbPods.
	events     map[string]podEvent
	devices    []deviceRow
	slurm      slurmSource
	containers []containerRow
	gpuIndex   map[string]string
	// bindings and bindingWorkloads are the Autopilot bindings and the
	// workloads they name.
	bindings         []gpuBinding
	bindingWorkloads map[string]*WorkloadInfo
	// nicBindings are the Autopilot NIC bindings, which name pods only.
	nicBindings []gpuBinding
}

// forgetEndedPods drops the event of an ended pod once a database read that
// started after the event, read before, no longer lists the pod as live; until
// then the event hides the database's stale row.
func (s *sources) forgetEndedPods(before time.Time) {
	for uid, ev := range s.events {
		if ev.info != nil || !ev.at.Before(before) {
			continue
		}
		if e, ok := s.dbPods[uid]; !ok || e.info == nil {
			delete(s.events, uid)
		}
	}
}

// WorkloadCache maps pods, devices, and nodes to workloads.
// Thread-safe for concurrent reads from the metrics/logs handlers.
type WorkloadCache struct {
	db                *sql.DB
	reconcileInterval time.Duration
	pollInterval      time.Duration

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
	// "nodeName" -> []*WorkloadInfo (all workloads on a node)
	nodeWorkloadMap map[string][]*WorkloadInfo
	// Slurm/Spur: job id -> task WorkloadInfo. The task is the workload (owner)
	// row keyed by "<infra>:<job_id>"; its per-node instances give node/device
	// membership. Used to attribute a GPU container (which reports its slurm
	// job_id) to the owning workload.
	jobWorkloadMap map[string]*WorkloadInfo
	// "nodeName|address" -> who holds the NIC there, from the NIC bindings.
	nicWorkloadMap map[string][]NICHolder
	// ambiguousNodes is how many nodes have a GPU container that several
	// workloads on the node could own, so it is attributed to none.
	ambiguousNodes int

	// srcMu guards src and runs one rebuild of the maps at a time.
	srcMu sync.Mutex
	src   sources

	// bindings is empty unless EnableBindings was called, nicBindings nil unless
	// EnableNICBindings was.
	bindings    []*bindingSource
	nicBindings *bindingSource

	// loadMu runs one database load at a time, so a slow one cannot swap in a
	// source read from an older snapshot than the one it replaces.
	loadMu sync.Mutex

	// Address reload requests within reloadDelay of each other are served by one reload.
	reloadMu      sync.Mutex
	reloadPending bool
	reloadRunning bool
	reloadDelay   time.Duration

	// Pod events within rebuildDelay of each other are served by one rebuild.
	rebuild      coalescer
	rebuildDelay time.Duration

	// eventsSynced reports whether Pod events flow; until then the database is reread every unsyncedInterval.
	eventsSynced     func() bool
	unsyncedInterval time.Duration
}

// NewWorkloadCache creates a new workload cache that rereads the database
// every reconcileInterval.
func NewWorkloadCache(db *sql.DB, reconcileInterval time.Duration) *WorkloadCache {
	if reconcileInterval <= 0 {
		reconcileInterval = DefaultReconcileInterval
	}
	c := &WorkloadCache{
		db:                    db,
		reconcileInterval:     reconcileInterval,
		pollInterval:          DefaultPollInterval,
		reloadDelay:           time.Second,
		rebuildDelay:          100 * time.Millisecond,
		podWorkloadMap:        make(map[string]*WorkloadInfo),
		podUIDWorkloadMap:     make(map[string]*WorkloadInfo),
		addressWorkloadMap:    make(map[string]*WorkloadInfo),
		nodeDeviceWorkloadMap: make(map[string]*WorkloadInfo),
		nodeWorkloadMap:       make(map[string][]*WorkloadInfo),
		jobWorkloadMap:        make(map[string]*WorkloadInfo),
		src:                   sources{events: map[string]podEvent{}},
	}
	c.rebuild.fn = func() { c.rebuildMaps() }
	return c
}

// SetPollInterval sets how often the Autopilot bindings and the Slurm/Spur
// jobs are reread; zero or less leaves them to device reports and the full
// reconcile. Call before Start.
func (c *WorkloadCache) SetPollInterval(d time.Duration) {
	c.pollInterval = d
}

// EnableBindings makes every refresh query an Autopilot device-to-pod binding
// metric and let it override the containerd-derived device attribution. Each
// call adds one metric with its own labels. A no-op when cfg.QueryURL is
// empty. Call before Start.
func (c *WorkloadCache) EnableBindings(cfg BindingConfig) {
	if cfg.QueryURL == "" {
		return
	}
	s := newBindingSource(cfg)
	c.bindings = append(c.bindings, s)
	klog.Infof("WorkloadCache bindings enabled: metric=%s max_stale=%v", s.cfg.Metric, s.cfg.MaxStale)
}

// Start reads the database, then rereads it every reconcile interval and polls
// the bindings and Slurm/Spur jobs every poll interval. Blocks until ctx is
// cancelled.
func (c *WorkloadCache) Start(ctx context.Context) {
	klog.Infof("WorkloadCache started: reconcile=%v poll=%v", c.reconcileInterval, c.pollInterval)

	c.refresh(ctx)

	reconcile := time.NewTicker(c.reconcileInterval)
	defer reconcile.Stop()
	var poll <-chan time.Time
	if c.pollInterval > 0 {
		t := time.NewTicker(c.pollInterval)
		defer t.Stop()
		poll = t.C
	}
	var unsynced <-chan time.Time
	if c.eventsSynced != nil {
		t := time.NewTicker(c.unsyncedInterval)
		defer t.Stop()
		unsynced = t.C
	}

	for {
		select {
		case <-ctx.Done():
			klog.Info("WorkloadCache stopped")
			return
		case <-reconcile.C:
			c.refresh(ctx)
		case <-poll:
			c.poll(ctx)
		case <-unsynced:
			if !c.eventsSynced() {
				c.refresh(ctx)
			}
		}
	}
}

// RefreshWhileUnsynced rereads the database every interval for as long as synced reports false: until the Pod
// events that fill in between reconciles flow, a new Pod would otherwise wait for the next reconcile. Call before
// Start.
func (c *WorkloadCache) RefreshWhileUnsynced(synced func() bool, interval time.Duration) {
	c.eventsSynced, c.unsyncedInterval = synced, interval
}

// SetPod records what an event says about a Kubernetes pod: info is the
// workload of a live (running or pending) pod, nil once it has ended or is
// gone. It wins over what the database says about the pod. info must not be
// changed afterwards.
func (c *WorkloadCache) SetPod(uid, name, node string, info *WorkloadInfo) {
	if uid == "" {
		return
	}
	c.srcMu.Lock()
	c.src.events[uid] = podEvent{podEntry: podEntry{name: name, nodes: splitNodes(node), info: info}, at: time.Now()}
	c.srcMu.Unlock()
	c.rebuild.request(c.rebuildDelay)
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
		"nic_workload":         len(c.nicWorkloadMap),
		"node_device_workload": len(c.nodeDeviceWorkloadMap),
		"node_workload":        len(c.nodeWorkloadMap),
		"job_workload":         len(c.jobWorkloadMap),
		"ambiguous_nodes":      c.ambiguousNodes,
	}
}

// AmbiguousNodes is how many nodes have a GPU container that several workloads
// on the node could own.
func (c *WorkloadCache) AmbiguousNodes() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ambiguousNodes
}

// WriteCacheMetrics writes the cache's metrics in the Prometheus text format.
func (c *WorkloadCache) WriteCacheMetrics(w io.Writer) {
	fmt.Fprintf(w, "# HELP telemetry_gateway_workload_ambiguous_nodes Nodes with a GPU container that several workloads on the node could own, left unattributed.\n")
	fmt.Fprintf(w, "# TYPE telemetry_gateway_workload_ambiguous_nodes gauge\n")
	fmt.Fprintf(w, "telemetry_gateway_workload_ambiguous_nodes %d\n", c.AmbiguousNodes())
}

// refresh rereads every source from the database. When a query fails every
// source stays as it was: swapping in partial ones would strip the workload
// from every metric and log line until the next refresh.
func (c *WorkloadCache) refresh(ctx context.Context) {
	c.loadMu.Lock()
	defer c.loadMu.Unlock()
	start := time.Now()
	keep := func(what string, err error) {
		klog.Errorf("WorkloadCache refresh keeps the previous maps: %s: %v", what, err)
	}

	dbPods, err := c.loadK8sPods(ctx)
	if err != nil {
		keep("kubernetes instances", err)
		return
	}
	slurm, tasks, err := c.loadSlurmSource(ctx)
	if err != nil {
		keep("slurm tasks", err)
		return
	}
	devices, containers, gpuIndex, err := c.loadDeviceSource(ctx)
	if err != nil {
		keep("devices", err)
		return
	}
	bindings, bindingWorkloads, err := c.loadBindingSource(ctx)
	if err != nil {
		keep("autopilot bindings", err)
		return
	}
	nicBindings := c.loadNICBindings(ctx)

	c.srcMu.Lock()
	c.src.dbPods = dbPods
	c.src.slurm = slurm
	c.src.devices, c.src.containers, c.src.gpuIndex = devices, containers, gpuIndex
	c.src.bindings, c.src.bindingWorkloads = bindings, bindingWorkloads
	c.src.nicBindings = nicBindings
	c.src.forgetEndedPods(start)
	c.rebuildLocked()
	c.srcMu.Unlock()

	c.mu.RLock()
	klog.V(2).Infof("WorkloadCache refreshed: %d workloads, pods=%d uids=%d nodes=%d slurm_devices=%d addresses=%d jobs=%d took=%v",
		len(dbPods)+tasks, len(c.podWorkloadMap), len(c.podUIDWorkloadMap), len(c.nodeWorkloadMap),
		len(c.nodeDeviceWorkloadMap), len(c.addressWorkloadMap), len(c.jobWorkloadMap), time.Since(start).Round(time.Millisecond))
	c.mu.RUnlock()
}

// poll rereads what no event reports: the Slurm/Spur jobs and the Autopilot
// bindings. The device bindings and containers are reread on device reports.
func (c *WorkloadCache) poll(ctx context.Context) {
	c.loadMu.Lock()
	defer c.loadMu.Unlock()
	slurm, _, err := c.loadSlurmSource(ctx)
	if err != nil {
		klog.Errorf("WorkloadCache poll keeps the previous maps: slurm tasks: %v", err)
		return
	}
	bindings, bindingWorkloads, err := c.loadBindingSource(ctx)
	if err != nil {
		klog.Errorf("WorkloadCache poll keeps the previous maps: autopilot bindings: %v", err)
		return
	}
	nicBindings := c.loadNICBindings(ctx)
	c.srcMu.Lock()
	c.src.slurm = slurm
	c.src.bindings, c.src.bindingWorkloads = bindings, bindingWorkloads
	c.src.nicBindings = nicBindings
	c.rebuildLocked()
	c.srcMu.Unlock()
}

// rebuildMaps builds the published maps from the sources.
func (c *WorkloadCache) rebuildMaps() {
	c.srcMu.Lock()
	defer c.srcMu.Unlock()
	c.rebuildLocked()
}

// rebuildLocked builds the published maps from the sources and swaps them in.
// The caller holds srcMu. Nothing here changes a WorkloadInfo: the maps are
// new, the values are the sources' own.
func (c *WorkloadCache) rebuildLocked() {
	s := &c.src
	podMap := make(map[string]*WorkloadInfo, len(s.dbPods)+len(s.events))
	uidMap := make(map[string]*WorkloadInfo, len(s.dbPods)+len(s.events))
	nodeMap := make(map[string][]*WorkloadInfo)
	add := func(uid string, e podEntry) {
		uidMap[uid] = e.info
		if e.name != "" {
			podMap[e.name] = e.info
		}
		for _, node := range e.nodes {
			nodeMap[node] = append(nodeMap[node], e.info)
		}
	}
	for uid, e := range s.dbPods {
		if _, ok := s.events[uid]; ok || e.info == nil {
			continue
		}
		add(uid, e)
	}
	for uid, ev := range s.events {
		if ev.info != nil {
			add(uid, ev.podEntry)
		}
	}
	for node, infos := range s.slurm.nodeMap {
		nodeMap[node] = append(nodeMap[node], infos...)
	}
	jobMap := s.slurm.jobMap
	if jobMap == nil {
		jobMap = map[string]*WorkloadInfo{}
	}
	deviceMap := make(map[string]*WorkloadInfo, len(s.slurm.deviceMap))
	for k, v := range s.slurm.deviceMap {
		deviceMap[k] = v
	}

	addressMap := make(map[string]*WorkloadInfo, len(s.devices))
	for _, d := range s.devices {
		if info := uidMap[d.podUID]; info != nil {
			addressMap[AddressKey(d.node, d.address)] = info
		}
	}
	ambiguous := applyContainers(s.containers, s.gpuIndex, jobMap, nodeMap, deviceMap, addressMap)

	if len(c.bindings) > 0 {
		overlay, used := buildBindingOverlay(s.bindings, s.bindingWorkloads, uidMap, s.gpuIndex)
		bindingEntries.Store(int64(used))
		overlay.apply(addressMap, deviceMap)
	}
	nicMap, nicUsed := buildNICMap(s.nicBindings, uidMap)
	nicBindingEntries.Store(int64(nicUsed))

	c.mu.Lock()
	c.podWorkloadMap = podMap
	c.podUIDWorkloadMap = uidMap
	c.nodeWorkloadMap = nodeMap
	c.nodeDeviceWorkloadMap = deviceMap
	c.addressWorkloadMap = addressMap
	c.nicWorkloadMap = nicMap
	c.jobWorkloadMap = jobMap
	c.ambiguousNodes = ambiguous
	c.mu.Unlock()
}

// loadK8sPods reads the live Kubernetes instances, each attributed to its root
// workload with every other workload it is linked to as an ancestor.
func (c *WorkloadCache) loadK8sPods(ctx context.Context) (map[string]podEntry, error) {
	pods := make(map[string]podEntry)
	if err := c.loadK8sInstances(ctx, pods); err != nil {
		return nil, err
	}
	if err := c.loadAncestorReferences(ctx, pods); err != nil {
		return nil, err
	}
	return pods, nil
}

// safeIdentityColumns are the SaFE id and workspace of an instance (alias wi):
// the identity labels the Pod informer keeps on it, and for the workspace the
// Pod's namespace, which is named after it. Both are empty for an instance of a
// workload SaFE did not dispatch.
const safeIdentityColumns = `COALESCE(wi.labels->>'primus-safe.workload.id', ''),
		       CASE WHEN COALESCE(wi.labels->>'primus-safe.workload.id', '') = '' THEN ''
		            ELSE COALESCE(NULLIF(wi.labels->>'primus-safe.workspace.id', ''), wi.namespace, '') END`

// loadK8sInstances indexes active Kubernetes instances by their root workload.
// A pod is an instance, so its uid and name come off the instance row:
// instance_id is the pod uid and name is the pod name.
func (c *WorkloadCache) loadK8sInstances(ctx context.Context, pods map[string]podEntry) error {
	rows, err := c.db.QueryContext(ctx, `
		SELECT wi.instance_id, COALESCE(wi.name, ''), w.infra_type, COALESCE(w.name, ''),
		       COALESCE(w.namespace, ''), COALESCE(w.user_name, ''), w.uid,
		       COALESCE(wi.nodes, ''), COALESCE(w.kind, ''),
		       `+safeIdentityColumns+`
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
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var instanceID, podName, infraType, name, namespace, userName, workloadUID, nodes, kind, safeID, workspace string
		if err := rows.Scan(&instanceID, &podName, &infraType, &name, &namespace, &userName, &workloadUID, &nodes, &kind,
			&safeID, &workspace); err != nil {
			klog.V(2).Infof("WorkloadCache k8s row scan error: %v", err)
			continue
		}
		pods[instanceID] = podEntry{
			name:  podName,
			nodes: splitNodes(nodes),
			info: &WorkloadInfo{
				WorkloadName: name,
				WorkloadUID:  workloadUID,
				WorkloadID:   safeID,
				Workspace:    workspace,
				User:         userName,
				Namespace:    namespace,
				InfraType:    infraType,
				Type:         kind,
			},
		}
	}
	return rows.Err()
}

// loadSlurmSource loads active Slurm/Spur workloads at TASK granularity: the
// workload (owner) row keyed by "<infra>:<job_id>" carries name/user/kind, and
// its per-node instances give node membership and the per-node GPU count. The
// job id (parent_id) indexes jobMap so a GPU container reporting its slurm
// job_id resolves to the owning task. Positional node:gpu_index fallbacks are
// seeded from the per-node instance GPU counts. It also returns the task count.
func (c *WorkloadCache) loadSlurmSource(ctx context.Context) (slurmSource, int, error) {
	s := slurmSource{
		jobMap:    make(map[string]*WorkloadInfo),
		nodeMap:   make(map[string][]*WorkloadInfo),
		deviceMap: make(map[string]*WorkloadInfo),
	}
	n, err := c.loadSlurmTasks(ctx, s.jobMap, s.nodeMap, s.deviceMap)
	if err != nil {
		return slurmSource{}, 0, err
	}
	return s, n, nil
}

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

// loadDeviceSource reads the active device bindings of pods, the active GPU
// containers and the GPU indexes.
func (c *WorkloadCache) loadDeviceSource(ctx context.Context) ([]deviceRow, []containerRow, map[string]string, error) {
	devices, err := c.loadAddressRows(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	containers, err := c.loadContainers(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	gpuIndex, err := c.loadGPUIndex(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	return devices, containers, gpuIndex, nil
}

// loadAddressRows reads the persisted workload_instance_device active rows. They
// are joined to pod -> workload when the maps are built: the authoritative,
// address-anchored metric-join source (ADR D8).
func (c *WorkloadCache) loadAddressRows(ctx context.Context) ([]deviceRow, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT instance_id, node_name, address
		FROM workload_instance_device
		WHERE end_at IS NULL
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []deviceRow
	for rows.Next() {
		var d deviceRow
		if err := rows.Scan(&d.podUID, &d.node, &d.address); err != nil {
			continue
		}
		if d.address == "" || d.node == "" {
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// loadContainers reads the active GPU containers of the `container` table
// (device-exporter docker mode), the AUTHORITATIVE Slurm/Spur device source.
func (c *WorkloadCache) loadContainers(ctx context.Context) ([]containerRow, error) {
	rows, err := c.db.QueryContext(ctx, `
		SELECT node_name, COALESCE(job_id, ''), COALESCE(addresses, '[]'::jsonb)
		FROM container
		WHERE end_at IS NULL AND gpu = TRUE
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []containerRow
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
		out = append(out, containerRow{node: node, jobID: jobID, addresses: addrs})
	}
	return out, rows.Err()
}

// applyContainers lays the Slurm/Spur device->workload mapping of the GPU
// containers over the maps, replacing the positional node:gpu_index guess for
// any node that has container data. Each container's workload is:
//  1. container.job_id -> workload (spur job id == slurm instance_id), when set;
//  2. else the single Slurm workload on the node (no guess when ambiguous).
//
// Results feed the same address-anchored addressMap that K8s uses (metric-join
// Strategy 1) plus the node:gpu_index map (Strategy 2 fallback). It returns how
// many nodes had a container that several workloads could own.
func applyContainers(
	containers []containerRow,
	addrIndex map[string]string,
	jobMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
	deviceMap map[string]*WorkloadInfo,
	addressMap map[string]*WorkloadInfo,
) int {
	covered := map[string]struct{}{}
	for _, cc := range containers {
		covered[cc.node] = struct{}{}
	}
	// Drop the positional guess for nodes we now have authoritative data for.
	for key := range deviceMap {
		if i := strings.LastIndex(key, ":"); i > 0 {
			if _, ok := covered[key[:i]]; ok {
				delete(deviceMap, key)
			}
		}
	}

	ambiguous := map[string]struct{}{}
	for _, cc := range containers {
		info, several := resolveContainerWorkload(cc.jobID, cc.node, jobMap, nodeMap)
		if several {
			ambiguous[cc.node] = struct{}{}
		}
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
	return len(ambiguous)
}

// resolveContainerWorkload maps a container to its owning workload: by spur job
// id when set, else the single Slurm workload on the node. When several could
// own it, it returns nil and reports so.
func resolveContainerWorkload(
	jobID, node string,
	jobMap map[string]*WorkloadInfo,
	nodeMap map[string][]*WorkloadInfo,
) (*WorkloadInfo, bool) {
	if jobID != "" {
		if info := jobMap[jobID]; info != nil {
			return info, false
		}
	}
	var only *WorkloadInfo
	for _, w := range nodeMap[node] {
		if !isSlurmLike(w.InfraType) {
			continue
		}
		// A task has one entry per instance row on the node; only another task makes it ambiguous.
		if only != nil && w != only {
			return nil, true
		}
		only = w
	}
	return only, false
}

// isSlurmLike reports whether the infra type follows the Slurm container
// attribution path. Spur is a Slurm-compatible controller (docker-based, job id
// == instance_id, no CRI/workload_instance_device), so it is handled identically to slurm.
func isSlurmLike(infraType string) bool {
	return infraType == "slurm" || infraType == "spur"
}

// loadAncestorReferences reads workload_instance_reference and gives every
// live instance (pod UID) every workload it is linked to as an ancestor. The
// WorkloadInfo values are new and not yet in a published map.
func (c *WorkloadCache) loadAncestorReferences(ctx context.Context, pods map[string]podEntry) error {
	// pods only holds live instances, so bound the scan to those rather than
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
		if e, ok := pods[instanceID]; ok && e.info != nil {
			e.info.addAncestor(workloadUID)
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

// loadBindingSource queries every binding metric and reads the workloads they
// name. A binding naming a workload resolves through the workload table, so it
// works without any workload_instances row; one naming a pod resolves through
// the pod index when the maps are built.
func (c *WorkloadCache) loadBindingSource(ctx context.Context) ([]gpuBinding, map[string]*WorkloadInfo, error) {
	if len(c.bindings) == 0 {
		return nil, nil, nil
	}
	var bindings []gpuBinding
	for _, s := range c.bindings {
		bindings = append(bindings, s.current(ctx)...)
	}
	if len(bindings) == 0 {
		return nil, nil, nil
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
		return nil, nil, err
	}
	return bindings, workloads, nil
}

// loadBindingWorkloads reads the live workloads named by bindings, keyed by
// the bound uid. Each is attributed to its root, like the Kubernetes
// instances, with the bound workload and its parent as ancestors. Its SaFE id
// and workspace are those of its newest SaFE instance, else those of the row
// SaFE pushed for it.
func (c *WorkloadCache) loadBindingWorkloads(ctx context.Context, uids []string) (map[string]*WorkloadInfo, error) {
	out := map[string]*WorkloadInfo{}
	if len(uids) == 0 {
		return out, nil
	}
	rows, err := c.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(NULLIF(w.root_uid, ''), w.uid), COALESCE(w.parent_uid, ''),
		       COALESCE(r.name, w.name, ''), COALESCE(r.namespace, w.namespace, ''),
		       COALESCE(r.user_name, w.user_name, ''), COALESCE(r.infra_type, w.infra_type),
		       COALESCE(r.kind, w.kind, ''),
		       COALESCE(NULLIF(wi.labels->>'primus-safe.workload.id', ''), NULLIF(w.labels->>'primus-safe.workload.id', ''),
		                CASE WHEN w.origin = 'primus-safe' THEN w.name END, ''),
		       COALESCE(NULLIF(wi.labels->>'primus-safe.workspace.id', ''), wi.namespace,
		                NULLIF(w.labels->>'primus-safe.workspace.id', ''), CASE WHEN w.origin = 'primus-safe' THEN w.namespace END, '')
		FROM workload w
		LEFT JOIN workload r ON r.uid = NULLIF(w.root_uid, '') AND r.deleted_at IS NULL
		LEFT JOIN LATERAL (
			SELECT i.labels, i.namespace
			FROM workload_instance_reference ref
			JOIN workload_instances i ON i.infra_type = ref.infra_type AND i.instance_id = ref.instance_id
			WHERE ref.workload_uid = w.uid AND i.labels ? 'primus-safe.workload.id'
			ORDER BY i.updated_at DESC LIMIT 1
		) wi ON TRUE
		WHERE w.uid = ANY($1) AND w.deleted_at IS NULL
	`, pq.Array(uids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid, root, parent, name, namespace, user, infraType, kind, safeID, workspace string
		if err := rows.Scan(&uid, &root, &parent, &name, &namespace, &user, &infraType, &kind, &safeID, &workspace); err != nil {
			klog.V(2).Infof("WorkloadCache binding workload scan error: %v", err)
			continue
		}
		if safeID == "" {
			workspace = ""
		}
		info := &WorkloadInfo{
			WorkloadName: name,
			WorkloadUID:  root,
			WorkloadID:   safeID,
			Workspace:    workspace,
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

// ReloadAddressMappings rereads the device bindings and GPU containers and
// rebuilds the address and device maps from them, with the pod index as it is
// now. A failed query keeps the current maps.
func (c *WorkloadCache) ReloadAddressMappings(ctx context.Context) {
	c.loadMu.Lock()
	defer c.loadMu.Unlock()
	devices, containers, gpuIndex, err := c.loadDeviceSource(ctx)
	if err != nil {
		klog.Errorf("WorkloadCache address reload keeps the previous maps: devices: %v", err)
		return
	}
	c.srcMu.Lock()
	c.src.devices, c.src.containers, c.src.gpuIndex = devices, containers, gpuIndex
	c.rebuildLocked()
	c.srcMu.Unlock()
}

// coalescer runs fn once for every burst of requests: requests that arrive
// while a run is pending or running are served by one more run after it.
type coalescer struct {
	fn      func()
	mu      sync.Mutex
	pending bool
	running bool
}

func (q *coalescer) request(delay time.Duration) {
	q.mu.Lock()
	q.pending = true
	if q.running {
		q.mu.Unlock()
		return
	}
	q.running = true
	q.mu.Unlock()
	go func() {
		for {
			time.Sleep(delay)
			q.mu.Lock()
			if !q.pending {
				q.running = false
				q.mu.Unlock()
				return
			}
			q.pending = false
			q.mu.Unlock()
			q.fn()
		}
	}()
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

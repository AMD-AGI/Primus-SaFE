/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// storageSyncInterval is how often the state of the backing storage is read.
	storageSyncInterval = time.Minute
	// storageProbeInterval is how often running disk probes are checked.
	storageProbeInterval = 5 * time.Second
	// storageScalingInterval is how often the state is read while the storage is changing.
	storageScalingInterval = 30 * time.Second
	// storageRetryInterval is how long a change that could not be carried out waits before it is tried again.
	storageRetryInterval = 10 * time.Minute
)

// StorageClusterReconciler keeps a StorageCluster in step with the storage backend on its hosting cluster.
type StorageClusterReconciler struct {
	client.Client
	clientManager *commonutils.ObjectManager

	mu sync.Mutex
	// retries holds the changes that are waiting before they are tried again, by storage cluster name
	retries map[string]storageRetry
}

// storageRetry is a change that could not be carried out for one generation of a storage cluster.
type storageRetry struct {
	generation int64
	after      time.Time
	problems   []string
}

// storageClients are the clients of the hosting cluster of a storage cluster.
type storageClients struct {
	kube kubernetes.Interface
	dyn  dynamic.Interface
	// logs reads the output of a pod container; the pods API of kube is used when it is nil
	logs func(ctx context.Context, namespace, name string, opts *corev1.PodLogOptions) ([]byte, error)
}

// ClientSet returns the typed client of the hosting cluster.
func (c *storageClients) ClientSet() kubernetes.Interface {
	return c.kube
}

// DynamicClient returns the dynamic client of the hosting cluster.
func (c *storageClients) DynamicClient() dynamic.Interface {
	return c.dyn
}

// PodLogs reads the output of a pod container on the hosting cluster.
func (c *storageClients) PodLogs(ctx context.Context, namespace, name string, opts *corev1.PodLogOptions) ([]byte, error) {
	if c.logs != nil {
		return c.logs(ctx, namespace, name, opts)
	}
	return c.kube.CoreV1().Pods(namespace).GetLogs(name, opts).DoRaw(ctx)
}

// storageNodeIndex looks up the SaFE nodes of a cluster by SaFE name and by Kubernetes node name.
type storageNodeIndex struct {
	byName    map[string]*v1.Node
	byK8sName map[string]*v1.Node
}

// diskRequest is the data disks a node still has to give to the storage.
type diskRequest struct {
	node    string
	k8sNode string
	count   int
}

// storageObservation is the state reported on the status of a storage cluster.
type storageObservation struct {
	phase    v1.StorageClusterPhase
	message  string
	health   string
	capacity v1.Capacity
	nodes    []v1.StorageNodeStatus
	// additions are the nodes whose added data disks wait for the weight of their storage daemons
	additions []v1.StorageDiskAddition
	removals  []v1.StorageDiskRemoval
	// tainted are the nodes providing data disks whose taints the storage daemons do not tolerate
	tainted []v1.StorageTaintedNode
	// imported and provisioned are the one-time steps already carried out
	imported    bool
	provisioned bool
}

// SetupStorageClusterController initializes and registers the StorageClusterReconciler with the controller manager.
func SetupStorageClusterController(mgr manager.Manager) error {
	r := &StorageClusterReconciler{
		Client:        mgr.GetClient(),
		clientManager: commonutils.NewObjectManagerSingleton(),
		retries:       map[string]storageRetry{},
	}
	if r.clientManager == nil {
		return fmt.Errorf("failed to new clientManager")
	}
	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.StorageCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup StorageCluster Controller successfully")
	return nil
}

// Reconcile installs or imports the backend, adds and removes data disks as requested and reports the state.
func (r *StorageClusterReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	sc := &v1.StorageCluster{}
	if err := r.Get(ctx, req.NamespacedName, sc); err != nil {
		if apierrors.IsNotFound(err) {
			r.clearRetry(req.Name)
		}
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	var result ctrlruntime.Result
	var err error
	switch {
	case !sc.GetDeletionTimestamp().IsZero():
		result, err = r.reconcileDelete(ctx, sc)
	case sc.Spec.Type != v1.StorageClusterCeph:
		return ctrlruntime.Result{}, nil
	default:
		if controllerutil.AddFinalizer(sc, v1.StorageFinalizer) {
			if err = r.Update(ctx, sc); err != nil {
				break
			}
		}
		result, err = r.reconcileCeph(ctx, sc)
	}
	if apierrors.IsConflict(err) {
		return ctrlruntime.Result{Requeue: true}, nil
	}
	return result, err
}

// hostingClients returns the clients of the hosting cluster of a storage cluster, or nil when the cluster
// is not reachable.
func (r *StorageClusterReconciler) hostingClients(sc *v1.StorageCluster) *storageClients {
	factory, err := commonutils.GetK8sClientFactory(r.clientManager, sc.Spec.Cluster)
	if err != nil || !factory.IsValid() {
		return nil
	}
	return &storageClients{kube: factory.ClientSet(), dyn: factory.DynamicClient()}
}

// reconcileCeph handles a storage cluster backed by a Rook CephCluster.
func (r *StorageClusterReconciler) reconcileCeph(ctx context.Context, sc *v1.StorageCluster) (ctrlruntime.Result, error) {
	factory := r.hostingClients(sc)
	if factory == nil {
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterPending,
			fmt.Sprintf("the cluster %s is not reachable", sc.Spec.Cluster)), storageSyncInterval)
	}
	return r.syncCeph(ctx, factory, sc)
}

// syncCeph brings the Rook CephCluster on the hosting cluster in step with the storage cluster and
// reports its state.
func (r *StorageClusterReconciler) syncCeph(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster) (ctrlruntime.Result, error) {
	nodes, err := r.listNodes(ctx, sc.Spec.Cluster)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	ceph, err := getCephCluster(ctx, factory.DynamicClient(), sc.CephNamespace(), sc.CephName())
	if apierrors.IsNotFound(err) {
		if sc.IsProvisioned() && !sc.Status.Provisioned {
			return r.provisionCeph(ctx, factory, sc, nodes)
		}
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterPending,
			fmt.Sprintf("the ceph cluster %s/%s is not found on cluster %s",
				sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster)), storageSyncInterval)
	}
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if sc.IsProvisioned() && !isCephCreatedBy(ceph, sc) {
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterFailed, fmt.Sprintf(
			"the ceph cluster %s/%s of cluster %s was not created by this storage cluster, adopt it instead",
			sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster)), storageSyncInterval)
	}
	imported := sc.Status.Imported
	if !imported && !sc.IsProvisioned() {
		if err = r.importNodes(ctx, sc, ceph, nodes); err != nil {
			if apierrors.IsConflict(err) {
				return ctrlruntime.Result{}, err
			}
			return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterFailed,
				fmt.Sprintf("failed to import the nodes of the ceph cluster: %v", err)), storageSyncInterval)
		}
		imported = true
	}
	if err = r.pruneNodes(ctx, sc, ceph, nodes); err != nil {
		return ctrlruntime.Result{}, err
	}

	tainted, err := r.listTaintedNodes(ctx, ceph, nodes)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	plan := planScale(sc, ceph, nodes)
	problems, removals := plan.problems, plan.removals
	requests := plan.requests
	if !sc.Spec.TolerateNodeTaints {
		var skipped []string
		requests, skipped = skipTaintedNodes(requests, tainted)
		problems = append(problems, skipped...)
	}
	probing := 0
	// Data disks are added before a removal starts; a removal that has started is finished first.
	removing := len(removals) > 0 && removals[0].Phase != v1.StorageRemovalPending
	switch {
	case len(requests) > 0 && !removing:
		if retry, waiting := r.getRetry(sc); waiting {
			problems = append(problems, retry.problems...)
			break
		}
		var found []string
		probing, found, err = r.scaleUp(ctx, factory, sc, ceph, requests, tainted)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if probing == 0 && len(found) > 0 {
			r.setRetry(sc, found)
		}
		problems = append(problems, found...)
	case len(removals) > 0:
		retry, waiting := r.getRetry(sc)
		if waiting && removals[0].Phase == v1.StorageRemovalPending {
			problems = append(problems, retry.problems...)
			break
		}
		done, refusal, err := r.advanceRemoval(ctx, factory, sc, ceph, nodes, &removals[0])
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if refusal != "" {
			r.setRetry(sc, []string{refusal})
			problems = append(problems, refusal)
		}
		if done {
			removals = removals[1:]
		}
		if len(removals) == 0 {
			removals = nil
		}
	default:
		r.clearRetry(sc.Name)
		if err = deleteDiskProbePods(ctx, factory.ClientSet(), sc, sc.CephNamespace()); err != nil {
			return ctrlruntime.Result{}, err
		}
	}

	obs, err := observeCeph(ctx, factory, sc, ceph, nodes)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	obs.removals, obs.imported, obs.provisioned = removals, imported, sc.Status.Provisioned
	if obs.tainted, err = r.listTaintedNodes(ctx, ceph, nodes); err != nil {
		return ctrlruntime.Result{}, err
	}
	var unweighed []string
	weighing := 0
	if obs.additions, weighing, unweighed, err = r.weighAdditions(ctx, factory, sc, ceph, obs.nodes); err != nil {
		return ctrlruntime.Result{}, err
	}
	problems = append(problems, unweighed...)
	creating := ""
	switch {
	case !sc.IsProvisioned():
	case obs.provisioned:
		if err = syncCephDaemonPlacement(ctx, factory.DynamicClient(), sc, ceph); err != nil {
			return ctrlruntime.Result{}, err
		}
	default:
		var failed bool
		if creating, failed, err = ensureCephResources(ctx, factory, sc, ceph); err != nil {
			return ctrlruntime.Result{}, err
		}
		obs.provisioned = creating == ""
		if failed {
			problems = append(problems, creating)
			creating = ""
		}
	}
	interval := storageSyncInterval
	switch {
	case probing > 0:
		obs.phase = v1.StorageClusterScaling
		obs.message = fmt.Sprintf("probing the data disks of %d nodes", probing)
		interval = storageProbeInterval
	case len(problems) > 0:
		obs.phase = v1.StorageClusterFailed
		obs.message = strings.Join(problems, "; ")
	case len(removals) > 0:
		obs.phase = v1.StorageClusterScaling
		obs.message = describeRemoval(&removals[0])
		if rest := len(removals) - 1; rest > 0 {
			obs.message += fmt.Sprintf("; %d more data disks are waiting to be removed", rest)
		}
		interval = storageProbeInterval
		if removals[0].Phase != v1.StorageRemovalPending {
			interval = storageScalingInterval
		}
	case creating != "":
		obs.phase = v1.StorageClusterCreating
		obs.message = creating
		interval = storageScalingInterval
	case weighing > 0:
		obs.phase = v1.StorageClusterScaling
		obs.message = fmt.Sprintf("giving %d storage daemons of the added data disks their weight", weighing)
		interval = storageProbeInterval
	case obs.phase == v1.StorageClusterScaling:
		interval = storageScalingInterval
	}
	return r.report(ctx, sc, obs, interval)
}

// lastObservation returns the state last reported for a storage cluster with a new phase and message.
func lastObservation(sc *v1.StorageCluster, phase v1.StorageClusterPhase, message string) storageObservation {
	return storageObservation{
		phase:    phase,
		message:  message,
		health:   sc.Status.Health,
		capacity: sc.Status.Capacity,
		nodes:    sc.Status.Nodes,

		additions: sc.Status.Additions,
		removals:  sc.Status.Removals,
		tainted:   sc.Status.TaintedNodes,

		imported:    sc.Status.Imported,
		provisioned: sc.Status.Provisioned,
	}
}

// listNodes indexes the SaFE nodes of a cluster.
func (r *StorageClusterReconciler) listNodes(ctx context.Context, cluster string) (*storageNodeIndex, error) {
	list, err := commonnodes.GetNodesOfCluster(ctx, r.Client, cluster, nil)
	if err != nil {
		return nil, err
	}
	index := &storageNodeIndex{byName: map[string]*v1.Node{}, byK8sName: map[string]*v1.Node{}}
	for i := range list {
		node := &list[i]
		index.byName[node.Name] = node
		if k8sName := node.GetK8sNodeName(); k8sName != "" {
			index.byK8sName[k8sName] = node
		}
	}
	return index, nil
}

// importNodes adds the nodes of an existing CephCluster that the spec does not list yet, each with the
// number of devices it already gives to the storage.
func (r *StorageClusterReconciler) importNodes(ctx context.Context, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured, nodes *storageNodeIndex) error {
	order, devices := cephNodeDevices(ceph)
	changed := false
	for _, k8sNode := range order {
		node := nodes.byK8sName[k8sNode]
		if node == nil || len(devices[k8sNode]) == 0 {
			continue
		}
		if _, ok := sc.GetNode(node.Name); ok {
			continue
		}
		sc.Spec.Nodes = append(sc.Spec.Nodes, v1.StorageNode{Name: node.Name, DiskCount: len(devices[k8sNode])})
		changed = true
	}
	if !changed {
		return nil
	}
	return r.Update(ctx, sc)
}

// pruneNodes drops the nodes of the spec that give no data disk to the storage any more.
func (r *StorageClusterReconciler) pruneNodes(ctx context.Context, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured, nodes *storageNodeIndex) error {
	if len(sc.Status.Removals) > 0 {
		return nil
	}
	_, devices := cephNodeDevices(ceph)
	kept := make([]v1.StorageNode, 0, len(sc.Spec.Nodes))
	for _, n := range sc.Spec.Nodes {
		if node := nodes.byName[n.Name]; n.DiskCount == 0 && node != nil && len(devices[node.GetK8sNodeName()]) == 0 {
			continue
		}
		kept = append(kept, n)
	}
	if len(kept) == len(sc.Spec.Nodes) {
		return nil
	}
	sc.Spec.Nodes = kept
	return r.Update(ctx, sc)
}

// scaleUp probes the nodes that need more data disks and, once every probe has finished, adds the blank
// disks it found to the CephCluster in one update. When a tainted node gives data disks, the same update
// lets the storage daemons tolerate every taint. The nodes are noted on the status first, so that the
// storage daemons of the added disks are given their weight. It returns the number of probes still
// running and the requests that could not be met.
func (r *StorageClusterReconciler) scaleUp(ctx context.Context, factory *storageClients, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured, requests []diskRequest, tainted []v1.StorageTaintedNode) (int, []string, error) {
	image := cephImage(ceph)
	if image == "" {
		return 0, []string{"the ceph cluster has no image to probe the data disks with"}, nil
	}
	_, devices := cephNodeDevices(ceph)
	probing, additions, problems, err := r.selectDisks(ctx, factory, sc, image, requests, devices)
	if err != nil || probing > 0 {
		return probing, nil, err
	}
	if len(additions) > 0 {
		if err = r.recordAdditions(ctx, factory, sc, requests, additions); err != nil {
			return 0, nil, err
		}
		if err = addCephDevices(ceph, additions); err != nil {
			return 0, nil, err
		}
		if sc.Spec.TolerateNodeTaints && addsOnTaintedNode(requests, additions, tainted) {
			if _, err = tolerateNodeTaints(ceph); err != nil {
				return 0, nil, err
			}
		}
		if isSafeCephCluster(ceph) {
			hosts := make([]string, 0, len(additions))
			for host := range additions {
				hosts = append(hosts, host)
			}
			sort.Strings(hosts)
			if err = addCephPlacementHosts(ceph, hosts); err != nil {
				return 0, nil, err
			}
		}
		if err = updateCephCluster(ctx, factory.DynamicClient(), ceph); err != nil {
			return 0, nil, err
		}
		klog.Infof("storage cluster %s: added data disks to ceph cluster %s/%s on cluster %s: %v",
			sc.Name, sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster, additions)
	}
	return 0, problems, nil
}

// listTaintedNodes returns the nodes providing data disks that carry taints the storage daemons do not
// tolerate, ordered by name.
func (r *StorageClusterReconciler) listTaintedNodes(ctx context.Context, ceph *unstructured.Unstructured,
	nodes *storageNodeIndex) ([]v1.StorageTaintedNode, error) {
	var tainted []v1.StorageTaintedNode
	for _, node := range nodes.byName {
		if taints := untoleratedTaints(ceph, node.Status.Taints); len(taints) > 0 {
			tainted = append(tainted, v1.StorageTaintedNode{Node: node.Name, Taints: taints})
		}
	}
	if len(tainted) == 0 {
		return nil, nil
	}
	flavors := &v1.NodeFlavorList{}
	if err := r.List(ctx, flavors); err != nil {
		return nil, err
	}
	withDisks := map[string]struct{}{}
	for i := range flavors.Items {
		if disk := flavors.Items[i].Spec.DataDisk; disk != nil && disk.Count > 0 {
			withDisks[flavors.Items[i].Name] = struct{}{}
		}
	}
	kept := tainted[:0]
	for _, t := range tainted {
		if _, ok := withDisks[v1.GetNodeFlavorId(nodes.byName[t.Node])]; ok {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Node < kept[j].Node })
	return kept, nil
}

// skipTaintedNodes leaves out the requests of tainted nodes. It returns the remaining requests and the
// reason each of the others is left out.
func skipTaintedNodes(requests []diskRequest, tainted []v1.StorageTaintedNode) ([]diskRequest, []string) {
	taints := map[string][]string{}
	for _, t := range tainted {
		taints[t.Node] = t.Taints
	}
	var kept []diskRequest
	var skipped []string
	for _, req := range requests {
		if found, ok := taints[req.node]; ok {
			skipped = append(skipped, fmt.Sprintf(
				"the data disks of node %s are not added: the storage daemons do not tolerate its taints %s",
				req.node, strings.Join(found, ", ")))
			continue
		}
		kept = append(kept, req)
	}
	return kept, skipped
}

// addsOnTaintedNode reports whether data disks are being added on a tainted node.
func addsOnTaintedNode(requests []diskRequest, additions map[string][]string, tainted []v1.StorageTaintedNode) bool {
	names := map[string]struct{}{}
	for _, t := range tainted {
		names[t.Node] = struct{}{}
	}
	for _, req := range requests {
		if _, ok := names[req.node]; ok && len(additions[req.k8sNode]) > 0 {
			return true
		}
	}
	return false
}

// selectDisks probes the nodes of the requests and, once every probe has finished, picks the requested
// number of blank data disks on each node, leaving out the devices already in use and the devices listed
// by the other CephClusters of the hosting cluster. It returns the number of probes still running, the
// picked device paths by Kubernetes node name and the requests that could not be met.
func (r *StorageClusterReconciler) selectDisks(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, image string, requests []diskRequest,
	devices map[string][]string) (int, map[string][]string, []string, error) {
	var problems []string
	reserved, err := otherCephDevices(ctx, factory.DynamicClient(), sc.CephNamespace(), sc.CephName())
	if err != nil {
		return 0, nil, nil, err
	}
	prefixes := devicePathPrefixes(devices)
	additions := map[string][]string{}
	probing := 0
	for i := range requests {
		req := &requests[i]
		dataDisk, err := r.getDataDisk(ctx, req.node)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		result, err := runDiskProbe(ctx, factory, sc, sc.CephNamespace(), req.k8sNode, image)
		if err != nil {
			return 0, nil, nil, err
		}
		switch {
		case !result.done:
			probing++
		case result.failure != "":
			problems = append(problems, result.failure)
		default:
			used := append(append([]string{}, devices[req.k8sNode]...), reserved[req.k8sNode]...)
			paths, found := result.inventory.selectBlankDisks(dataDisk, used, prefixes, req.count)
			if paths == nil {
				problems = append(problems, fmt.Sprintf("the node %s needs %d blank data disks of %s, found %d",
					req.node, req.count, dataDisk.Quantity.String(), found))
				continue
			}
			additions[req.k8sNode] = paths
		}
	}
	if probing > 0 {
		return probing, nil, nil, nil
	}
	return 0, additions, problems, deleteDiskProbePods(ctx, factory.ClientSet(), sc, sc.CephNamespace())
}

// getDataDisk returns the dataDisk of the node flavor of a node.
func (r *StorageClusterReconciler) getDataDisk(ctx context.Context, nodeName string) (*v1.DiskFlavor, error) {
	node := &v1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return nil, err
	}
	flavorId := v1.GetNodeFlavorId(node)
	nf := &v1.NodeFlavor{}
	if err := r.Get(ctx, client.ObjectKey{Name: flavorId}, nf); err != nil {
		return nil, fmt.Errorf("failed to get the node flavor %q of node %s: %v", flavorId, nodeName, err)
	}
	if nf.Spec.DataDisk == nil || nf.Spec.DataDisk.Count <= 0 {
		return nil, fmt.Errorf("the node flavor %s of node %s has no dataDisk", flavorId, nodeName)
	}
	return nf.Spec.DataDisk, nil
}

// observeCeph reads the health, the capacity and the per-node devices and daemons of the CephCluster.
// The phase is Scaling while a node has fewer running daemons than the devices listed for it.
func observeCeph(ctx context.Context, factory *storageClients, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured, nodes *storageNodeIndex) (storageObservation, error) {
	obs := storageObservation{phase: v1.StorageClusterReady, health: cephHealth(ceph), capacity: cephCapacity(ceph)}
	osds, err := listCephOsds(ctx, factory.ClientSet(), sc.CephNamespace())
	if err != nil {
		return obs, err
	}
	order, devices := cephNodeDevices(ceph)
	for k8sNode := range osds {
		if _, ok := devices[k8sNode]; !ok {
			order = append(order, k8sNode)
		}
	}
	starting := 0
	for _, k8sNode := range order {
		status := v1.StorageNodeStatus{Name: k8sNode, Devices: devices[k8sNode], Osds: osds[k8sNode]}
		if node := nodes.byK8sName[k8sNode]; node != nil {
			status.Name = node.Name
			status.Flavor = v1.GetNodeFlavorId(node)
		}
		ready := 0
		for _, osd := range status.Osds {
			if osd.Ready {
				ready++
			}
		}
		if missing := len(status.Devices) - ready; missing > 0 {
			starting += missing
		}
		obs.nodes = append(obs.nodes, status)
	}
	sort.Slice(obs.nodes, func(i, j int) bool { return obs.nodes[i].Name < obs.nodes[j].Name })
	if starting > 0 {
		obs.phase = v1.StorageClusterScaling
		obs.message = fmt.Sprintf("waiting for %d storage daemons to start", starting)
	}
	return obs, nil
}

// report writes the observation to the status when it differs and schedules the next reconcile.
func (r *StorageClusterReconciler) report(ctx context.Context, sc *v1.StorageCluster,
	obs storageObservation, interval time.Duration) (ctrlruntime.Result, error) {
	status := v1.StorageClusterStatus{
		Phase:        obs.phase,
		Message:      obs.message,
		Health:       obs.health,
		Capacity:     obs.capacity,
		Nodes:        obs.nodes,
		Additions:    obs.additions,
		Removals:     obs.removals,
		TaintedNodes: obs.tainted,
		Imported:     obs.imported,
		Provisioned:  obs.provisioned,
		UpdateTime:   sc.Status.UpdateTime,
	}
	if !apiequality.Semantic.DeepEqual(status, sc.Status) {
		status.UpdateTime = &metav1.Time{Time: time.Now().UTC()}
		sc.Status = status
		if err := r.Status().Update(ctx, sc); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	return ctrlruntime.Result{RequeueAfter: interval}, nil
}

// getRetry returns the pending retry of the current generation of a storage cluster.
func (r *StorageClusterReconciler) getRetry(sc *v1.StorageCluster) (storageRetry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	retry, ok := r.retries[sc.Name]
	if !ok || retry.generation != sc.Generation || time.Now().After(retry.after) {
		return storageRetry{}, false
	}
	return retry, true
}

// setRetry delays the next attempt to change a storage cluster and keeps the reasons of the delay.
func (r *StorageClusterReconciler) setRetry(sc *v1.StorageCluster, problems []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.retries[sc.Name] = storageRetry{generation: sc.Generation, after: time.Now().Add(storageRetryInterval), problems: problems}
}

// clearRetry forgets the pending retry of a storage cluster.
func (r *StorageClusterReconciler) clearRetry(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.retries, name)
}

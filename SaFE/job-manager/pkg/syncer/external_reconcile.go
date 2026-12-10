/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package syncer

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

const (
	// externalReconcileInterval is the period of the reconciliation.
	externalReconcileInterval = time.Minute
	// externalReconcileTimeout bounds the lists one pass sends to one cluster.
	externalReconcileTimeout = 30 * time.Second
	// externalRecordsTimeout bounds, apart from the lists, the reads of the
	// workloads of one cluster and of their pod records, which come from the
	// database when status offload is enabled.
	externalRecordsTimeout = 30 * time.Second
	// externalListPageSize is the page size of each list sent to a data plane.
	externalListPageSize = 500

	// missingInSafeSettle is how old a pod must be before the lack of a record
	// of it counts: the add event writes the record within seconds.
	missingInSafeSettle = 30 * time.Second
	// missingInVKSettle and phaseDiffSettle are how long a record without its
	// pod, or a pod whose phase its record does not show, must have been seen
	// before it counts. Both are seen only from pass to pass, so with them a
	// disagreement counts once two passes a period apart have seen it: a
	// delete or a phase change in flight is applied by then.
	missingInVKSettle = 30 * time.Second
	phaseDiffSettle   = 30 * time.Second
	// orphanSettle is how long an object of an ended or missing workload must
	// have been seen before it counts: teardown deletes the objects, and a
	// pod that does not go is force-deleted after ForceDeleteDelaySeconds.
	orphanSettle = 2 * time.Minute
)

var externalProvisioningRequestGVR = schema.GroupVersionResource{
	Group: "autoscaling.x-k8s.io", Version: "v1", Resource: "provisioningrequests",
}

// externalReconciler periodically lists each external cluster through its
// apiserver, not the informer cache, compares what it finds with what SaFE
// holds, and publishes the result as safe_external_* gauges. It is a second
// view that does not depend on the event stream, and it only reads: it never
// creates, changes or deletes an object, a workload status or a database row.
type externalReconciler struct {
	r   *SyncerReconciler
	now func() time.Time
	// listTimeout and recordsTimeout are the budgets of the two stages of a
	// pass, externalReconcileTimeout and externalRecordsTimeout.
	listTimeout    time.Duration
	recordsTimeout time.Duration
	// listProvisioningRequests lists the ProvisioningRequests of a cluster.
	listProvisioningRequests func(ctx context.Context, clientSets *ClusterClientSets) ([]objectRef, error)
	// listMeshOwners lists the MonarchMeshes of workloads of a cluster, keyed
	// by namespace/name.
	listMeshOwners func(ctx context.Context, clientSets *ClusterClientSets) (map[string]objectRef, error)
	// clusters holds, per external cluster, what passes carry to the next one.
	clusters map[string]*externalClusterState
}

// externalClusterState is what the passes over one cluster remember.
type externalClusterState struct {
	// workspaces are the workspaces the last successful pass reported.
	workspaces map[string]struct{}
	// firstSeen is when each disagreement that has a settle time was first seen.
	firstSeen map[string]time.Time
	// busyAt is, per node, the last pass that saw a workload pod on it.
	busyAt map[string]time.Time
}

// objectRef is the part of a data-plane object the reconciliation reads.
type objectRef struct {
	namespace  string
	name       string
	uid        string
	workloadId string
	// workloadUid is the uid of the workload run that made the object.
	workloadUid string
}

// dataPlaneObjects is what one pass lists from a cluster.
type dataPlaneObjects struct {
	// pods are the workload pods of the external workspaces.
	pods                 []corev1.Pod
	nodes                []corev1.Node
	podTemplates         []objectRef
	provisioningRequests []objectRef
	// meshOwners are the MonarchMeshes, keyed by namespace/name, listed when
	// a mesh pod does not carry its workload label yet.
	meshOwners map[string]objectRef
	// otherBusy and otherLastEnd are, per node, what the workload pods outside
	// the external workspaces tell of it: whether one is unfinished there, and
	// when the last ended one finished. The pods themselves are not kept.
	otherBusy    map[string]bool
	otherLastEnd map[string]time.Time
	// unavailable are the optional lists the client may not read.
	unavailable map[string]bool
}

// notePodOutside keeps what a workload pod outside the external workspaces
// tells of its node.
func (o *dataPlaneObjects) notePodOutside(pod *corev1.Pod) {
	node := pod.Spec.NodeName
	if node == "" {
		return
	}
	if o.otherBusy == nil {
		o.otherBusy, o.otherLastEnd = map[string]bool{}, map[string]time.Time{}
	}
	if !isPodDone(pod) {
		o.otherBusy[node] = true
	} else if end := podEndTime(pod); end.After(o.otherLastEnd[node]) {
		o.otherLastEnd[node] = end
	}
}

// optionalList tells, for the error of an optional list, whether the pass can
// go on without it. A list whose API the cluster does not serve has no
// objects; one the client may not read is taken as empty and marked
// unavailable; any other error fails the pass.
func (o *dataPlaneObjects) optionalList(resource string, err error) error {
	switch {
	case err == nil, apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil
	case apierrors.IsForbidden(err):
		if o.unavailable == nil {
			o.unavailable = map[string]bool{}
		}
		o.unavailable[resource] = true
		return nil
	}
	return err
}

// ownerOf returns the workload of a pod and the uid of the workload run that
// made it: its labels, or those of its MonarchMesh for a mesh pod the syncer
// has not stamped yet.
func (o *dataPlaneObjects) ownerOf(pod *corev1.Pod) (workloadId, workloadUid string) {
	workloadId, workloadUid = v1.GetWorkloadId(pod), v1.GetLabel(pod, v1.WorkloadUidLabel)
	if mesh := pod.Labels[monarchMeshLabel]; mesh != "" {
		owner := o.meshOwners[pod.Namespace+"/"+mesh]
		if workloadId == "" {
			workloadId = owner.workloadId
		}
		if workloadUid == "" {
			workloadUid = owner.workloadUid
		}
	}
	return workloadId, workloadUid
}

// workloadView is what the reconciliation reads of a SaFE workload.
type workloadView struct {
	workspace string
	ended     bool
	// dispatched is false until the workload is dispatched: the syncer records
	// no pod of it before.
	dispatched bool
	// rayJob is set for a RayJob, whose records the syncer keeps one per head
	// and submitter slot, see pruneStaleRayJobPods.
	rayJob bool
	// run holds the uid and the adopted uid of the workload, which tell its
	// objects from those of an earlier workload of the same name.
	run *v1.Workload
	// records are the pod records of a workload that has not ended.
	records []v1.WorkloadPod
	// timeout and startTime are the workload's timeout, zero when it has none,
	// and the start its timeout counts from, zero before it is set; see
	// WorkloadTTLController.
	timeout   time.Duration
	startTime time.Time
	// dispatchCount is the number of the workload's current dispatch, which
	// its pods carry in their labels.
	dispatchCount int
}

// timeoutEnd returns when the timeout of the workload ends, and false when
// its timeout does not run at now: it has no timeout or no start time, or it
// has already ended and waits for the TTL controller to stop the workload.
func (v *workloadView) timeoutEnd(now time.Time) (time.Time, bool) {
	if v.timeout <= 0 || v.startTime.IsZero() {
		return time.Time{}, false
	}
	end := v.startTime.Add(v.timeout)
	return end, end.After(now)
}

// ofEarlierDispatch reports whether a pod was made by an earlier dispatch of
// the workload. The dispatcher creates the objects of a dispatch before it
// counts the dispatch on the workload, so a pod may carry a later count for a
// moment; a pod without a count is taken as current.
func (v *workloadView) ofEarlierDispatch(pod *corev1.Pod) bool {
	n := v1.GetWorkloadDispatchCnt(pod)
	return n > 0 && n < v.dispatchCount
}

// owns reports whether an object made by the workload run workloadUid belongs
// to this workload, see isStaleWorkloadGeneration.
func (v *workloadView) owns(workloadUid string) bool {
	return v != nil && !v.ended && !isStaleWorkloadGeneration(v.run, workloadUid)
}

// recordsPod reports whether the syncer keeps a record of a pod of this
// workload: none before the workload is dispatched, and, for a RayJob, none
// of a pod whose head or submitter slot holds the record of another pod.
func (v *workloadView) recordsPod(pod *corev1.Pod) bool {
	if !v.dispatched {
		return false
	}
	if v.rayJob {
		slot := getRayJobPodSlotKey(pod.Name)
		for i := range v.records {
			if v.records[i].PodId != pod.Name && getRayJobPodSlotKey(v.records[i].PodId) == slot {
				return false
			}
		}
	}
	return true
}

func newExternalReconciler(r *SyncerReconciler) *externalReconciler {
	e := &externalReconciler{
		r:                        r,
		now:                      time.Now,
		listTimeout:              externalReconcileTimeout,
		recordsTimeout:           externalRecordsTimeout,
		listProvisioningRequests: listProvisioningRequests,
		clusters:                 map[string]*externalClusterState{},
	}
	e.listMeshOwners = e.listMonarchMeshes
	return e
}

// Start implements manager.Runnable.
func (e *externalReconciler) Start(ctx context.Context) error {
	ticker := time.NewTicker(externalReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			e.runOnce(ctx)
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (e *externalReconciler) NeedLeaderElection() bool {
	return true
}

// runOnce reconciles every cluster that hosts an external workspace, and
// removes the series of a cluster that no longer does.
func (e *externalReconciler) runOnce(ctx context.Context) {
	workspaceList := &v1.WorkspaceList{}
	if err := e.r.List(ctx, workspaceList); err != nil {
		klog.ErrorS(err, "failed to list workspaces for external reconciliation")
		return
	}
	clusters := map[string]map[string]struct{}{}
	for i := range workspaceList.Items {
		ws := &workspaceList.Items[i]
		if !v1.IsExternalWorkspace(ws) || ws.Spec.Cluster == "" {
			continue
		}
		if clusters[ws.Spec.Cluster] == nil {
			clusters[ws.Spec.Cluster] = map[string]struct{}{}
		}
		clusters[ws.Spec.Cluster][ws.Name] = struct{}{}
	}
	for cluster := range e.clusters {
		if _, ok := clusters[cluster]; !ok {
			e.forgetCluster(cluster)
		}
	}
	for cluster, workspaces := range clusters {
		e.reconcileCluster(ctx, cluster, workspaces)
	}
}

// forgetCluster removes the series and the state of a cluster.
func (e *externalReconciler) forgetCluster(cluster string) {
	jmmetrics.DeleteExternalReconcileSeries(cluster)
	delete(e.clusters, cluster)
}

// reconcileCluster runs one pass over one cluster. A pass that fails at any
// read publishes nothing, so the series keep the last successful pass.
func (e *externalReconciler) reconcileCluster(ctx context.Context, cluster string, workspaces map[string]struct{}) {
	clientSets, err := GetClusterClientSets(e.r.clusterClientSets, cluster)
	if err != nil {
		// The cluster has no client: it was removed, or is not set up yet.
		e.forgetCluster(cluster)
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, e.listTimeout)
	objs, err := e.listDataPlane(listCtx, clientSets, workspaces)
	cancel()
	if err != nil {
		passFailed(listCtx, cluster, jmmetrics.StageDataplane, err)
		return
	}
	recordsCtx, cancel := context.WithTimeout(ctx, e.recordsTimeout)
	workloads, err := e.listWorkloads(recordsCtx, cluster, workspaces, objs)
	cancel()
	if err != nil {
		passFailed(recordsCtx, cluster, jmmetrics.StageRecords, err)
		return
	}
	state := e.clusters[cluster]
	if state == nil {
		state = &externalClusterState{}
		e.clusters[cluster] = state
	}
	now := e.now()
	report := state.compare(now, workspaces, objs, workloads)
	// The cluster may have been removed, and its series deleted, while the pass
	// read it: then publish nothing, and the next pass forgets the cluster.
	if current, err := GetClusterClientSets(e.r.clusterClientSets, cluster); err != nil || current != clientSets {
		return
	}
	jmmetrics.SetExternalClusterReport(cluster, report, now)
	for ws := range state.workspaces {
		if _, ok := workspaces[ws]; !ok {
			jmmetrics.DeleteExternalWorkspaceSeries(cluster, ws)
		}
	}
	state.workspaces = workspaces
}

// passFailed counts and logs a pass of a cluster that failed at stage, as a
// timeout when the deadline of its budget ctx passed.
func passFailed(ctx context.Context, cluster, stage string, err error) {
	reason := jmmetrics.ReasonError
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = jmmetrics.ReasonTimeout
	}
	jmmetrics.IncExternalReconcileFailure(cluster, stage, reason)
	klog.ErrorS(err, "external reconciliation pass failed", "cluster", cluster, "stage", stage, "reason", reason)
}

// listDataPlane lists, in pages, the workload pods, the virtual nodes, and the
// PodTemplates and ProvisioningRequests of workloads of a cluster. The mesh
// pods of workspaces that the syncer has not labelled with their workload yet
// are listed too, with the MonarchMeshes that own them, so the pass does not
// depend on the syncer having handled them. Only the pods of the external
// workspaces are kept; of the others, only what they tell of their nodes.
// Nodes, PodTemplates and ProvisioningRequests are optional, see optionalList.
func (e *externalReconciler) listDataPlane(ctx context.Context, clientSets *ClusterClientSets,
	workspaces map[string]struct{}) (*dataPlaneObjects, error) {
	factory := clientSets.ClientFactory()
	if factory == nil || factory.ClientSet() == nil || !factory.IsValid() {
		return nil, fmt.Errorf("the client of the cluster is not valid")
	}
	cs := factory.ClientSet()
	objs := &dataPlaneObjects{}
	// The unlabelled mesh pods are listed first: a pod labelled between the
	// two lists is then in both, and kept once, rather than in neither.
	listed := map[apitypes.UID]bool{}
	err := listPages(monarchMeshLabel+",!"+v1.WorkloadIdLabel, func(opts metav1.ListOptions) (string, error) {
		list, err := cs.CoreV1().Pods(corev1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return "", err
		}
		for i := range list.Items {
			if _, ok := workspaces[list.Items[i].Namespace]; ok {
				objs.pods = append(objs.pods, list.Items[i])
				listed[list.Items[i].UID] = true
			}
		}
		return list.Continue, nil
	})
	if err != nil {
		return nil, err
	}
	if len(objs.pods) > 0 {
		if objs.meshOwners, err = e.listMeshOwners(ctx, clientSets); err != nil {
			return nil, err
		}
	}
	err = listPages(v1.WorkloadIdLabel, func(opts metav1.ListOptions) (string, error) {
		list, err := cs.CoreV1().Pods(corev1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return "", err
		}
		for i := range list.Items {
			pod := &list.Items[i]
			if listed[pod.UID] {
				continue
			}
			if _, ok := workspaces[pod.Namespace]; ok {
				objs.pods = append(objs.pods, *pod)
			} else {
				objs.notePodOutside(pod)
			}
		}
		return list.Continue, nil
	})
	if err != nil {
		return nil, err
	}
	err = listPages(v1.VirtualKubeletTypeLabelKey+"="+v1.VirtualKubeletTypeLabelValue,
		func(opts metav1.ListOptions) (string, error) {
			list, err := cs.CoreV1().Nodes().List(ctx, opts)
			if err != nil {
				return "", err
			}
			objs.nodes = append(objs.nodes, list.Items...)
			return list.Continue, nil
		})
	if err != nil {
		objs.nodes = nil
		if err = objs.optionalList(jmmetrics.ListNodes, err); err != nil {
			return nil, err
		}
	}
	err = listPages(v1.WorkloadIdLabel, func(opts metav1.ListOptions) (string, error) {
		list, err := cs.CoreV1().PodTemplates(corev1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return "", err
		}
		for i := range list.Items {
			objs.podTemplates = append(objs.podTemplates, objectRefOf(&list.Items[i].ObjectMeta))
		}
		return list.Continue, nil
	})
	if err != nil {
		objs.podTemplates = nil
		if err = objs.optionalList(jmmetrics.ListPodTemplates, err); err != nil {
			return nil, err
		}
	}
	if objs.provisioningRequests, err = e.listProvisioningRequests(ctx, clientSets); err != nil {
		objs.provisioningRequests = nil
		if err = objs.optionalList(jmmetrics.ListProvisioningRequests, err); err != nil {
			return nil, err
		}
	}
	return objs, nil
}

// listProvisioningRequests lists the ProvisioningRequests of workloads of a
// cluster.
func listProvisioningRequests(ctx context.Context, clientSets *ClusterClientSets) ([]objectRef, error) {
	dyn := clientSets.ClientFactory().DynamicClient()
	if dyn == nil {
		return nil, fmt.Errorf("the cluster has no dynamic client")
	}
	var refs []objectRef
	err := listPages(v1.WorkloadIdLabel, func(opts metav1.ListOptions) (string, error) {
		list, err := dyn.Resource(externalProvisioningRequestGVR).Namespace(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return "", err
		}
		for i := range list.Items {
			refs = append(refs, objectRefOf(&list.Items[i]))
		}
		return list.GetContinue(), nil
	})
	return refs, err
}

// listMonarchMeshes lists the MonarchMeshes of workloads of a cluster, keyed by
// namespace/name, through the resource template the syncer reads them by.
func (e *externalReconciler) listMonarchMeshes(ctx context.Context,
	clientSets *ClusterClientSets) (map[string]objectRef, error) {
	rt, err := commonworkload.GetResourceTemplateByGVK(ctx, e.r.Client, commonworkload.MonarchMeshWorkloadGVK())
	if err != nil {
		return nil, err
	}
	factory := clientSets.ClientFactory()
	gvr, err := jobutils.ConvertGVKToGVR(factory.Mapper(), rt.ToSchemaGVK())
	if err != nil {
		return nil, err
	}
	dyn := factory.DynamicClient()
	if dyn == nil {
		return nil, fmt.Errorf("the cluster has no dynamic client")
	}
	owners := map[string]objectRef{}
	err = listPages(v1.WorkloadIdLabel, func(opts metav1.ListOptions) (string, error) {
		list, err := dyn.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return "", err
		}
		for i := range list.Items {
			item := &list.Items[i]
			owners[item.GetNamespace()+"/"+item.GetName()] = objectRefOf(item)
		}
		return list.GetContinue(), nil
	})
	return owners, err
}

// listPages sends list with selector, one page of externalListPageSize at a
// time, until it returns no continue token.
func listPages(selector string, list func(metav1.ListOptions) (string, error)) error {
	opts := metav1.ListOptions{LabelSelector: selector, Limit: externalListPageSize}
	for {
		next, err := list(opts)
		if err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		opts.Continue = next
	}
}

func objectRefOf(meta metav1.Object) objectRef {
	return objectRef{
		namespace:   meta.GetNamespace(),
		name:        meta.GetName(),
		uid:         string(meta.GetUID()),
		workloadId:  v1.GetWorkloadId(meta),
		workloadUid: v1.GetLabel(meta, v1.WorkloadUidLabel),
	}
}

// listWorkloads reads the workloads of a cluster and those the listed objects
// name, keyed by name. A workload that does not exist has a nil entry.
func (e *externalReconciler) listWorkloads(ctx context.Context, cluster string,
	workspaces map[string]struct{}, objs *dataPlaneObjects) (map[string]*workloadView, error) {
	list := &v1.WorkloadList{}
	if err := e.r.List(ctx, list, client.MatchingLabels{v1.ClusterIdLabel: cluster}); err != nil {
		return nil, err
	}
	views := make(map[string]*workloadView, len(list.Items))
	for i := range list.Items {
		view, err := e.viewOf(ctx, &list.Items[i], workspaces)
		if err != nil {
			return nil, err
		}
		views[list.Items[i].Name] = view
	}
	named := make([]string, 0, len(objs.pods))
	for i := range objs.pods {
		workloadId, _ := objs.ownerOf(&objs.pods[i])
		named = append(named, workloadId)
	}
	for _, refs := range [][]objectRef{objs.podTemplates, objs.provisioningRequests} {
		for _, ref := range refs {
			named = append(named, ref.workloadId)
		}
	}
	for _, name := range named {
		if _, ok := views[name]; ok || name == "" {
			continue
		}
		w := &v1.Workload{}
		if err := e.r.Get(ctx, client.ObjectKey{Name: name}, w); err != nil {
			if apierrors.IsNotFound(err) {
				views[name] = nil
				continue
			}
			return nil, err
		}
		view, err := e.viewOf(ctx, w, workspaces)
		if err != nil {
			return nil, err
		}
		views[name] = view
	}
	return views, nil
}

// viewOf reads a workload, with the pod records SaFE holds for it when it is
// in one of workspaces and has not ended: in the database when its status is
// offloaded there (see hydrateWorkloadStatusFromDB), in its status otherwise.
func (e *externalReconciler) viewOf(ctx context.Context, w *v1.Workload,
	workspaces map[string]struct{}) (*workloadView, error) {
	view := &workloadView{workspace: w.Spec.Workspace, ended: w.IsEnd(), run: &v1.Workload{},
		dispatched: v1.IsWorkloadDispatched(w), rayJob: commonworkload.IsRayJob(w)}
	view.run.UID = w.UID
	view.timeout = time.Duration(w.GetTimeout()) * time.Second
	view.dispatchCount = v1.GetWorkloadDispatchCnt(w)
	if w.Status.StartTime != nil {
		view.startTime = w.Status.StartTime.Time
	}
	if adopted := v1.GetAnnotation(w, v1.WorkloadAdoptUidAnnotation); adopted != "" {
		v1.SetAnnotation(view.run, v1.WorkloadAdoptUidAnnotation, adopted)
	}
	if _, ok := workspaces[view.workspace]; !ok || view.ended {
		return view, nil
	}
	hydrated := w.DeepCopy()
	if err := e.r.hydrateWorkloadStatusFromDB(ctx, w.Name, hydrated); err != nil {
		return nil, err
	}
	view.records = hydrated.Status.Pods
	return view, nil
}

// finding is one disagreement or orphan a pass found.
type finding struct {
	kind      string
	orphan    bool
	workspace string
	// since is when it began as the objects show, zero when only the passes
	// that saw it tell.
	since time.Time
}

func settleOf(f *finding) time.Duration {
	if f.orphan {
		return orphanSettle
	}
	switch f.kind {
	case jmmetrics.MismatchMissingInSafe:
		return missingInSafeSettle
	case jmmetrics.MismatchMissingInVK:
		return missingInVKSettle
	default:
		return phaseDiffSettle
	}
}

// compare builds the report of one pass over a cluster from what was listed
// from it and what SaFE holds, and carries what the next pass needs.
func (s *externalClusterState) compare(now time.Time, workspaces map[string]struct{},
	objs *dataPlaneObjects, workloads map[string]*workloadView) *jmmetrics.ExternalClusterReport {
	report := jmmetrics.NewExternalClusterReport(workspaces)
	for resource := range objs.unavailable {
		report.Unavailable[resource] = true
	}
	findings := map[string]*finding{}
	busy := make(map[string]bool, len(objs.otherBusy))
	for node := range objs.otherBusy {
		busy[node] = true
	}
	lastEnd := make(map[string]time.Time, len(objs.otherLastEnd))
	for node, end := range objs.otherLastEnd {
		lastEnd[node] = end
	}
	matched := map[string]map[string]bool{}
	nodeLease := make(map[string]time.Time, len(objs.nodes))
	for i := range objs.nodes {
		if end, ok := v1.ExternalLeaseEndFromLabels(objs.nodes[i].Labels); ok {
			nodeLease[objs.nodes[i].Name] = end
		}
	}
	// Per dispatched workload: leaseEnd is the earliest lease end of the nodes
	// its unfinished pods run on, bound marks one with an unfinished pod on a
	// node, waitsForNode one with an unfinished pod without a node, and hasPod
	// one with any pod that is not being deleted.
	leaseEnd := map[string]time.Time{}
	bound := map[string]bool{}
	waitsForNode := map[string]bool{}
	hasPod := map[string]bool{}

	for i := range objs.pods {
		pod := &objs.pods[i]
		done := isPodDone(pod)
		if node := pod.Spec.NodeName; node != "" {
			if !done {
				busy[node] = true
			} else if end := podEndTime(pod); end.After(lastEnd[node]) {
				lastEnd[node] = end
			}
		}
		ws := report.Workspaces[pod.Namespace]
		if ws == nil {
			continue
		}
		ws.Pods[jmmetrics.PodPhaseLabel(string(pod.Status.Phase))]++
		if !done {
			if pod.Spec.NodeName != "" {
				ws.BudgetGPU[jmmetrics.BudgetRunning] += podGPURequest(pod)
			} else {
				ws.BudgetGPU[jmmetrics.BudgetWaiting] += podGPURequest(pod)
			}
		}
		// A pod of an earlier workload of the same name is not the current
		// workload's: the syncer ignores it, and it is an orphan.
		workloadId, workloadUid := objs.ownerOf(pod)
		view := workloads[workloadId]
		if !view.owns(workloadUid) {
			findings["orphan/pod/"+pod.Namespace+"/"+pod.Name+"/"+string(pod.UID)] =
				&finding{kind: jmmetrics.OrphanPod, orphan: true}
			continue
		}
		record := recordOfPod(view.records, pod)
		if record != nil {
			if matched[workloadId] == nil {
				matched[workloadId] = map[string]bool{}
			}
			matched[workloadId][record.PodId] = true
		}
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		// Pods left over from before a workload went back to the queue, or
		// from an earlier dispatch, are not where it runs.
		current := view.dispatched && !view.ofEarlierDispatch(pod)
		if current {
			hasPod[workloadId] = true
		}
		if current && !done {
			if node := pod.Spec.NodeName; node == "" {
				waitsForNode[workloadId] = true
			} else {
				bound[workloadId] = true
				if end, ok := nodeLease[node]; ok {
					if at, seen := leaseEnd[workloadId]; !seen || end.Before(at) {
						leaseEnd[workloadId] = end
					}
				}
			}
		}
		key := pod.Namespace + "/" + pod.Name + "/" + string(pod.UID)
		switch {
		case record == nil && !view.recordsPod(pod):
			// The syncer keeps no record of this pod: there is nothing to compare.
		case record == nil:
			findings[jmmetrics.MismatchMissingInSafe+"/"+key] = &finding{
				kind: jmmetrics.MismatchMissingInSafe, workspace: pod.Namespace, since: pod.CreationTimestamp.Time}
		case isPhaseDiff(record, pod):
			findings[jmmetrics.MismatchPhaseDiff+"/"+key] = &finding{
				kind: jmmetrics.MismatchPhaseDiff, workspace: pod.Namespace}
		}
	}

	for workloadId, view := range workloads {
		if view == nil || view.ended {
			continue
		}
		ws := report.Workspaces[view.workspace]
		if ws == nil {
			continue
		}
		// A dispatched workload waits while none of its unfinished pods has a
		// node: a pod waits for one, or there is no pod yet. One whose pods have
		// all ended is finishing, not waiting.
		if end, ok := view.timeoutEnd(now); ok {
			if !view.dispatched || !bound[workloadId] && (waitsForNode[workloadId] || !hasPod[workloadId]) {
				ws.TimeoutWhileWaiting++
			}
			if lease, ok := leaseEnd[workloadId]; ok && end.After(lease) {
				ws.LeaseShortfall++
			}
		}
		for i := range view.records {
			record := &view.records[i]
			if matched[workloadId][record.PodId] || v1.IsPodTerminated(record) || record.EndTime != "" {
				continue
			}
			findings[jmmetrics.MismatchMissingInVK+"/"+workloadId+"/"+record.PodId+"/"+record.PodUid] = &finding{
				kind: jmmetrics.MismatchMissingInVK, workspace: view.workspace}
		}
	}

	for _, group := range []struct {
		kind string
		refs []objectRef
	}{
		{jmmetrics.OrphanPodTemplate, objs.podTemplates},
		{jmmetrics.OrphanProvisioningRequest, objs.provisioningRequests},
	} {
		for _, ref := range group.refs {
			if _, ok := report.Workspaces[ref.namespace]; !ok {
				continue
			}
			if workloads[ref.workloadId].owns(ref.workloadUid) {
				continue
			}
			findings["orphan/"+group.kind+"/"+ref.namespace+"/"+ref.name+"/"+ref.uid] =
				&finding{kind: group.kind, orphan: true}
		}
	}

	firstSeen := make(map[string]time.Time, len(findings))
	for key, f := range findings {
		since := f.since
		if since.IsZero() {
			since = now
			if at, ok := s.firstSeen[key]; ok {
				since = at
			}
			firstSeen[key] = since
		}
		if now.Sub(since) < settleOf(f) {
			continue
		}
		if f.orphan {
			report.Orphans[f.kind]++
		} else {
			report.Workspaces[f.workspace].Mismatch[f.kind]++
		}
	}
	s.firstSeen = firstSeen
	s.countIdleNodes(now, report, objs.nodes, busy, lastEnd)
	return report
}

// countIdleNodes counts the virtual nodes of each workspace that carry no
// unfinished workload pod, and how long the longest idle of them has been so:
// since the latest of its creation, the end of the last workload pod listed on
// it, and the last pass that saw a workload pod on it. A pod deleted before a
// pass saw it leaves no trace, so the time is an upper bound.
func (s *externalClusterState) countIdleNodes(now time.Time, report *jmmetrics.ExternalClusterReport,
	nodes []corev1.Node, busy map[string]bool, lastEnd map[string]time.Time) {
	busyAt := make(map[string]time.Time, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		if v1.ExternalProviderFromLabels(node.Labels) == "" {
			continue
		}
		ws := report.Workspaces[v1.ExternalWorkspaceIDFromLabels(node.Labels)]
		if ws == nil {
			continue
		}
		if busy[node.Name] {
			busyAt[node.Name] = now
			continue
		}
		since := node.CreationTimestamp.Time
		if end := lastEnd[node.Name]; end.After(since) {
			since = end
		}
		if at, ok := s.busyAt[node.Name]; ok {
			busyAt[node.Name] = at
			if at.After(since) {
				since = at
			}
		}
		ws.IdleNodes++
		if idle := now.Sub(since); idle > ws.IdleOldest {
			ws.IdleOldest = idle
		}
	}
	s.busyAt = busyAt
}

// isPodDone reports whether a pod has reached a terminal phase.
func isPodDone(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// recordOfPod returns the record of a pod: of its name, and of its uid when
// the record carries one.
func recordOfPod(records []v1.WorkloadPod, pod *corev1.Pod) *v1.WorkloadPod {
	for i := range records {
		r := &records[i]
		if r.PodId == pod.Name && (r.PodUid == "" || r.PodUid == string(pod.UID)) {
			return r
		}
	}
	return nil
}

// isPhaseDiff reports whether a record shows another phase than its pod has.
// A record without a phase says nothing, and an ended pod is not told apart
// from an ended record (Stopped is SaFE's word for a pod taken away).
func isPhaseDiff(record *v1.WorkloadPod, pod *corev1.Pod) bool {
	if record.Phase == "" || record.Phase == pod.Status.Phase {
		return false
	}
	return !(isPodDone(pod) && v1.IsPodTerminated(record))
}

// podEndTime returns when the last container of an ended pod finished, zero
// when its statuses do not say.
func podEndTime(pod *corev1.Pod) time.Time {
	var end time.Time
	for i := range pod.Status.ContainerStatuses {
		if t := pod.Status.ContainerStatuses[i].State.Terminated; t != nil && t.FinishedAt.After(end) {
			end = t.FinishedAt.Time
		}
	}
	return end
}

// podGPURequest returns the GPUs a pod requests: per GPU resource, the
// effective request the scheduler uses, summed over the resources.
func podGPURequest(pod *corev1.Pod) int64 {
	var total int64
	for _, name := range []corev1.ResourceName{common.AmdGpu, common.NvidiaGpu} {
		total += podResourceRequest(pod, name)
	}
	return total
}

// podResourceRequest returns the effective request of a pod for one resource:
// the larger of what its containers and restartable (sidecar) init containers
// ask together, and the peak while the init containers run, when each init
// container asks with the sidecars started before it.
func podResourceRequest(pod *corev1.Pod, name corev1.ResourceName) int64 {
	var sidecars, initPeak int64
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		n := containerRequest(c, name)
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars += n
			n = 0
		}
		if sidecars+n > initPeak {
			initPeak = sidecars + n
		}
	}
	running := sidecars
	for i := range pod.Spec.Containers {
		running += containerRequest(&pod.Spec.Containers[i], name)
	}
	if initPeak > running {
		return initPeak
	}
	return running
}

// containerRequest returns what a container requests of a resource; one that
// sets only a limit of an extended resource requests that limit.
func containerRequest(c *corev1.Container, name corev1.ResourceName) int64 {
	if q, ok := c.Resources.Requests[name]; ok {
		return q.Value()
	}
	if q, ok := c.Resources.Limits[name]; ok {
		return q.Value()
	}
	return 0
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

// isVirtualKubeletNode reports whether the execution-cluster node is a provider virtual node.
// type=virtual-kubelet alone is shared by third-party virtual kubelets, so the provider
// identity label is required as well.
func isVirtualKubeletNode(node *corev1.Node) bool {
	return node != nil && node.Labels[v1.VirtualKubeletTypeLabelKey] == v1.VirtualKubeletTypeLabelValue &&
		v1.ExternalProviderFromLabels(node.Labels) != ""
}

// adminNodeNameForK8sNode resolves the SaFE Node name for an execution-cluster node.
// Virtual kubelets are named after the k8s node; managed nodes carry the SaFE id label.
func adminNodeNameForK8sNode(node *corev1.Node) string {
	if node == nil {
		return ""
	}
	if id := v1.GetNodeId(node); id != "" {
		return id
	}
	if isVirtualKubeletNode(node) {
		return node.Name
	}
	return ""
}

// admitVirtualKubelet ensures a SaFE Node exists for a provider virtual node whose workspace
// is marked external. The provider never writes the SaFE CR; SaFE owns create and update.
//
// Returns the admin node name when admission applied or the object already exists, and an
// empty name when the node is not eligible (wrong type, missing identity, or non-external
// workspace). Errors are transport or API failures that should be retried.
func (r *NodeK8sReconciler) admitVirtualKubelet(ctx context.Context, clusterName string,
	k8sNode *corev1.Node) (string, error) {
	if !isVirtualKubeletNode(k8sNode) {
		return "", nil
	}
	if !commonconfig.IsExternalExecutionEnable() {
		klog.V(4).Infof("skip virtual kubelet %s: external execution disabled", k8sNode.Name)
		return "", nil
	}
	workspaceID := v1.ExternalWorkspaceIDFromLabels(k8sNode.Labels)
	if workspaceID == "" {
		klog.V(4).Infof("skip virtual kubelet %s: missing %s (or legacy %s)",
			k8sNode.Name, v1.ExternalWorkspaceLabel, v1.ExternalWorkspaceLabelLegacy)
		return "", nil
	}
	workspace := &v1.Workspace{}
	if err := r.Get(ctx, apitypes.NamespacedName{Name: workspaceID}, workspace); err != nil {
		if apierrors.IsNotFound(err) {
			klog.V(4).Infof("skip virtual kubelet %s: workspace %s not found", k8sNode.Name, workspaceID)
			return "", nil
		}
		return "", err
	}
	if !v1.IsExternalWorkspace(workspace) {
		klog.V(4).Infof("skip virtual kubelet %s: workspace %s is not external", k8sNode.Name, workspaceID)
		return "", nil
	}
	if workspace.Spec.NodeFlavor == "" {
		return "", commonerrors.NewBadRequest(fmt.Sprintf("external workspace %s has no nodeFlavor", workspaceID))
	}

	provider := v1.ExternalProviderFromLabels(k8sNode.Labels)
	allocationID := v1.ExternalAllocationIDFromLabels(k8sNode.Labels)
	generationRaw := v1.ExternalGenerationFromLabels(k8sNode.Labels)
	if provider == "" || allocationID == "" || generationRaw == "" {
		klog.V(4).Infof("skip virtual kubelet %s: incomplete allocation identity", k8sNode.Name)
		return "", nil
	}
	generation, err := strconv.ParseInt(generationRaw, 10, 64)
	if err != nil || generation <= 0 {
		return "", commonerrors.NewBadRequest(fmt.Sprintf("virtual kubelet %s has invalid generation %q", k8sNode.Name, generationRaw))
	}
	hostKey := v1.ExternalHostKeyFromAnnotations(k8sNode.Annotations)

	desired := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: k8sNode.Name,
			Labels: map[string]string{
				v1.DisplayNameLabel:  k8sNode.Name,
				v1.ClusterIdLabel:    clusterName,
				v1.NodeIdLabel:       k8sNode.Name,
				v1.WorkspaceIdLabel:  workspaceID,
				v1.NodeFlavorIdLabel: workspace.Spec.NodeFlavor,
			},
		},
		Spec: v1.NodeSpec{
			Cluster:       pointer.String(clusterName),
			Workspace:     pointer.String(workspaceID),
			Hostname:      pointer.String(k8sNode.Name),
			LifecycleMode: v1.NodeLifecycleExternal,
			// The CRD still requires these object fields on every Node. External capacity
			// has no nodeTemplate to clone and no SSH secret; empty references satisfy
			// OpenAPI without enabling the native bootstrap path (webhook skips SSH/IP
			// checks when lifecycleMode is external).
			NodeTemplate: &corev1.ObjectReference{},
			SSHSecret:    &corev1.ObjectReference{},
			NodeFlavor: &corev1.ObjectReference{
				APIVersion: v1.SchemeGroupVersion.String(),
				Kind:       v1.NodeFlavorKind,
				Name:       workspace.Spec.NodeFlavor,
			},
			ExternalRef: &v1.NodeExternalRef{
				Provider:     provider,
				AllocationId: allocationID,
				Generation:   generation,
				HostKey:      hostKey,
			},
		},
	}
	if ip := v1.GetAnnotation(k8sNode, v1.ExternalFrontEndIPv4Annotation); ip != "" {
		v1.SetAnnotation(desired, v1.ExternalFrontEndIPv4Annotation, ip)
	}

	existing := &v1.Node{}
	err = r.Get(ctx, apitypes.NamespacedName{Name: k8sNode.Name}, existing)
	if apierrors.IsNotFound(err) {
		if err = r.Create(ctx, desired); err != nil {
			return "", err
		}
		klog.Infof("admitted external node %s for virtual kubelet in cluster %s workspace %s",
			k8sNode.Name, clusterName, workspaceID)
		return k8sNode.Name, nil
	}
	if err != nil {
		return "", err
	}
	if !existing.IsExternal() {
		return "", commonerrors.NewBadRequest(fmt.Sprintf("node %s exists but is not lifecycleMode external", existing.Name))
	}
	// The allocation identity is immutable, so an admin Node left from a retired allocation
	// is deleted and admitted afresh on a later pass.
	if !sameAllocation(existing.Spec.ExternalRef, desired.Spec.ExternalRef) {
		if existing.GetDeletionTimestamp().IsZero() {
			if err = r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
				return "", err
			}
			klog.Infof("deleted admin node %s of retired allocation %s; virtual kubelet now holds %s",
				existing.Name, existing.Spec.ExternalRef.AllocationId, allocationID)
		}
		return "", fmt.Errorf("admin node %s is being replaced for allocation %s", existing.Name, allocationID)
	}
	if err = r.patchAdmittedExternalNode(ctx, existing, desired); err != nil {
		return "", err
	}
	return existing.Name, nil
}

// sameAllocation reports whether two references name the same provider allocation generation.
func sameAllocation(a, b *v1.NodeExternalRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Provider == b.Provider && a.AllocationId == b.AllocationId && a.Generation == b.Generation
}

// patchAdmittedExternalNode updates mutable admission fields after create. lifecycleMode and
// the allocation identity keys stay immutable; hostKey may appear after the first observation
// freeze, and the front-end IPv4 follows the virtual kubelet. Spec cluster/workspace/flavor
// are not rewritten here -- the validating webhook treats those as immutable once set.
func (r *NodeK8sReconciler) patchAdmittedExternalNode(ctx context.Context, existing, desired *v1.Node) error {
	patch := client.MergeFrom(existing.DeepCopy())
	changed := false
	if existing.Spec.ExternalRef != nil && desired.Spec.ExternalRef != nil {
		if existing.Spec.ExternalRef.HostKey == "" && desired.Spec.ExternalRef.HostKey != "" {
			existing.Spec.ExternalRef.HostKey = desired.Spec.ExternalRef.HostKey
			changed = true
		}
	}
	for _, k := range []string{v1.ClusterIdLabel, v1.NodeIdLabel, v1.WorkspaceIdLabel, v1.NodeFlavorIdLabel, v1.DisplayNameLabel} {
		if v, ok := desired.Labels[k]; ok {
			if v1.SetLabel(existing, k, v) {
				changed = true
			}
		}
	}
	if ip := v1.GetAnnotation(desired, v1.ExternalFrontEndIPv4Annotation); ip != "" {
		if v1.SetAnnotation(existing, v1.ExternalFrontEndIPv4Annotation, ip) {
			changed = true
		}
	} else if v1.RemoveAnnotation(existing, v1.ExternalFrontEndIPv4Annotation) {
		changed = true
	}
	if !changed {
		return nil
	}
	return r.Patch(ctx, existing, patch)
}

// gcOrphanedExternalAdminNodes deletes SaFE Nodes whose matching virtual kubelet is gone.
// Event-driven delete covers the steady state; this pass recovers from missed Delete events
// after an informer reconnect or a controller restart.
func (r *NodeK8sReconciler) gcOrphanedExternalAdminNodes(ctx context.Context, clusterName string) error {
	if clusterName == "" || !commonconfig.IsExternalExecutionEnable() {
		return nil
	}
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, clusterName)
	if err != nil || !k8sClients.IsValid() {
		return fmt.Errorf("the cluster(%s) clients is not ready", clusterName)
	}
	list := &v1.NodeList{}
	if err = r.List(ctx, list); err != nil {
		return err
	}
	var orphans []*v1.Node
	// notVK are the SaFE Nodes kept because a node of their name exists that is not a virtual kubelet.
	notVK := map[string]struct{}{}
	var lookupErr error
	for i := range list.Items {
		admin := &list.Items[i]
		if !admin.IsExternal() || admin.GetSpecCluster() != clusterName {
			continue
		}
		if !admin.GetDeletionTimestamp().IsZero() {
			continue
		}
		var node *corev1.Node
		node, err = getNodeByInformer(ctx, k8sClients, admin.Name)
		if err == nil {
			if !isVirtualKubeletNode(node) {
				notVK[admin.Name] = struct{}{}
			}
			continue
		}
		if !apierrors.IsNotFound(err) {
			lookupErr = err
			break
		}
		orphans = append(orphans, admin)
	}
	if lookupErr == nil && r.externalNodes != nil {
		r.externalNodes.reportOrphanedAdminNodes(clusterName, orphans, notVK)
	}
	for _, admin := range orphans {
		if err = r.Delete(ctx, admin); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		klog.Infof("deleted orphaned external adminNode %s: virtual kubelet missing in cluster %s",
			admin.Name, clusterName)
	}
	return lookupErr
}

const (
	// externalNodeReportInterval is the period of the external node report.
	externalNodeReportInterval = time.Minute
	// externalNodeMismatchSettle is how long a virtual kubelet without its SaFE Node, or a
	// SaFE Node without its virtual kubelet, must have been so before it counts: admission
	// creates the SaFE Node, and the delete event removes it, within seconds.
	externalNodeMismatchSettle = 30 * time.Second
)

// externalNodeReporter publishes, per external workspace, its virtual kubelet nodes by state
// and their smallest remaining lease, and, per cluster, the virtual kubelets and SaFE Nodes
// that have no counterpart. It reads the node informer cache of each cluster and the SaFE
// Nodes from the manager's cache, so it sends no request to a data plane, and it only reads.
type externalNodeReporter struct {
	r   *NodeK8sReconciler
	now func() time.Time
	mu  sync.Mutex
	// clusters holds, per cluster that has series, what passes carry to the next one.
	clusters map[string]*externalNodeClusterState
}

// externalNodeClusterState is what the passes over one cluster remember.
type externalNodeClusterState struct {
	// workspaces are the workspaces the last pass reported.
	workspaces map[string]struct{}
	// missingSince is when each SaFE Node was first seen without its virtual kubelet.
	missingSince map[string]time.Time
	// crWithoutVK are the SaFE Nodes the last count of cr_without_vk took in.
	crWithoutVK map[string]struct{}
}

func newExternalNodeReporter(r *NodeK8sReconciler) *externalNodeReporter {
	return &externalNodeReporter{
		r:        r,
		now:      time.Now,
		clusters: map[string]*externalNodeClusterState{},
	}
}

// Start implements manager.Runnable.
func (e *externalNodeReporter) Start(ctx context.Context) error {
	ticker := time.NewTicker(externalNodeReportInterval)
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

// NeedLeaderElection makes the reporter run only on the elected leader.
func (e *externalNodeReporter) NeedLeaderElection() bool { return true }

// runOnce reports every cluster that hosts an external workspace, and removes the series of a
// cluster that no longer does.
func (e *externalNodeReporter) runOnce(ctx context.Context) {
	clusters := map[string]map[string]struct{}{}
	if commonconfig.IsExternalExecutionEnable() {
		workspaceList := &v1.WorkspaceList{}
		if err := e.r.List(ctx, workspaceList); err != nil {
			klog.ErrorS(err, "failed to list workspaces for the external node report")
			return
		}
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
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for cluster := range e.clusters {
		if _, ok := clusters[cluster]; !ok {
			e.forgetCluster(cluster)
		}
	}
	if len(clusters) == 0 {
		return
	}
	adminList := &v1.NodeList{}
	if err := e.r.List(ctx, adminList); err != nil {
		klog.ErrorS(err, "failed to list nodes for the external node report")
		return
	}
	for cluster, workspaces := range clusters {
		e.reportCluster(cluster, workspaces, adminList.Items)
	}
}

// forgetCluster removes the series and the state of a cluster.
func (e *externalNodeReporter) forgetCluster(cluster string) {
	rmmetrics.DeleteExternalNodeClusterSeries(cluster)
	delete(e.clusters, cluster)
}

func (e *externalNodeReporter) state(cluster string) *externalNodeClusterState {
	state := e.clusters[cluster]
	if state == nil {
		state = &externalNodeClusterState{}
		e.clusters[cluster] = state
	}
	return state
}

// externalWorkspaceNodes is what one pass found for one external workspace.
type externalWorkspaceNodes struct {
	states   map[string]int
	hasLease bool
	leaseMin time.Duration
}

// reportCluster runs one pass over one cluster. A cluster whose node informer has not synced
// publishes nothing, so its series keep the last pass; one that has no client any more was
// removed, and its series go.
func (e *externalNodeReporter) reportCluster(cluster string, workspaces map[string]struct{}, adminNodes []v1.Node) {
	k8sNodes, err := e.r.cachedK8sNodes(cluster)
	if err != nil {
		if _, clientErr := utils.GetK8sClientFactory(e.r.clientManager, cluster); clientErr != nil {
			e.forgetCluster(cluster)
		} else {
			klog.V(4).Infof("skip external node report of cluster %s: %v", cluster, err)
		}
		return
	}
	now := e.now()
	state := e.state(cluster)
	found := make(map[string]*externalWorkspaceNodes, len(workspaces))
	for ws := range workspaces {
		found[ws] = &externalWorkspaceNodes{states: map[string]int{}}
	}
	admins := make(map[string]*v1.Node, len(adminNodes))
	for i := range adminNodes {
		if adminNodes[i].IsExternal() && adminNodes[i].GetSpecCluster() == cluster {
			admins[adminNodes[i].Name] = &adminNodes[i]
		}
	}
	// Stricter than the orphan pass, which deletes a SaFE Node only once no node of its name
	// exists: a node of that name that is not a virtual kubelet is counted here and kept there.
	// A terminating virtual kubelet is present, since its SaFE Node goes only on the delete event.
	present := make(map[string]bool, len(k8sNodes))
	vkWithoutCR := 0
	for _, node := range k8sNodes {
		if !isVirtualKubeletNode(node) {
			continue
		}
		present[node.Name] = true
		if !node.GetDeletionTimestamp().IsZero() {
			continue
		}
		ws := found[v1.ExternalWorkspaceIDFromLabels(node.Labels)]
		if ws == nil {
			continue
		}
		ws.states[externalNodeState(node)]++
		if end, ok := externalLeaseEnd(node); ok {
			if remaining := end.Sub(now); !ws.hasLease || remaining < ws.leaseMin {
				ws.hasLease, ws.leaseMin = true, remaining
			}
		}
		// A SaFE Node being deleted is no counterpart; the settle time runs from its deletion.
		since := node.CreationTimestamp.Time
		if admin := admins[node.Name]; admin != nil {
			deleted := admin.GetDeletionTimestamp()
			if deleted.IsZero() {
				continue
			}
			if deleted.After(since) {
				since = deleted.Time
			}
		}
		if now.Sub(since) >= externalNodeMismatchSettle {
			vkWithoutCR++
		}
	}
	missingSince := map[string]time.Time{}
	crWithoutVK := map[string]struct{}{}
	for i := range adminNodes {
		admin := &adminNodes[i]
		if !admin.IsExternal() || admin.GetSpecCluster() != cluster ||
			!admin.GetDeletionTimestamp().IsZero() || present[admin.Name] {
			continue
		}
		since := now
		if at, ok := state.missingSince[admin.Name]; ok {
			since = at
		}
		missingSince[admin.Name] = since
		if created := admin.CreationTimestamp.Time; created.After(since) {
			since = created
		}
		if now.Sub(since) >= externalNodeMismatchSettle {
			crWithoutVK[admin.Name] = struct{}{}
		}
	}
	state.missingSince = missingSince
	state.crWithoutVK = crWithoutVK

	for ws, nodes := range found {
		rmmetrics.SetExternalNodes(cluster, ws, nodes.states)
		rmmetrics.SetExternalNodeLeaseRemaining(cluster, ws, nodes.leaseMin, nodes.hasLease)
	}
	rmmetrics.SetExternalNodeCRMismatch(cluster, rmmetrics.MismatchVKWithoutCR, vkWithoutCR)
	rmmetrics.SetExternalNodeCRMismatch(cluster, rmmetrics.MismatchCRWithoutVK, len(crWithoutVK))
	for ws := range state.workspaces {
		if _, ok := workspaces[ws]; !ok {
			rmmetrics.DeleteExternalNodeWorkspaceSeries(cluster, ws)
		}
	}
	state.workspaces = workspaces
}

// reportOrphanedAdminNodes adds the SaFE Nodes the orphan pass found without any node of their
// name to the last count of cr_without_vk, before the pass deletes them. Every orphan lacks a
// virtual kubelet as the report means it, and the SaFE Nodes the pass keeps stay counted as the
// report left them. Only the settle time differs: the report waits until a SaFE Node has been
// missing its virtual kubelet that long, while the pass, which cannot tell when the virtual
// kubelet went, counts an orphan once the SaFE Node is that old. Such an orphan may count here
// and never in the report, but the pass deletes it and the next report sees it gone.
//
// The last count can predate a rebuild of the informer, so of the SaFE Nodes it holds only those
// the pass just found held by a node that is not a virtual kubelet (notVK) stay counted.
func (e *externalNodeReporter) reportOrphanedAdminNodes(cluster string, orphans []*v1.Node,
	notVK map[string]struct{}) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	state := e.state(cluster)
	counted := make(map[string]struct{}, len(state.crWithoutVK)+len(orphans))
	for name := range state.crWithoutVK {
		if _, ok := notVK[name]; ok {
			counted[name] = struct{}{}
		}
	}
	for _, admin := range orphans {
		if now.Sub(admin.CreationTimestamp.Time) >= externalNodeMismatchSettle {
			counted[admin.Name] = struct{}{}
		}
	}
	rmmetrics.SetExternalNodeCRMismatch(cluster, rmmetrics.MismatchCRWithoutVK, len(counted))
}

// cachedK8sNodes returns the nodes of a cluster from its node informer cache, once the informer
// that was started for the cluster's current client has synced.
func (r *NodeK8sReconciler) cachedK8sNodes(cluster string) ([]*corev1.Node, error) {
	r.nodeInformerMu.Lock()
	started := r.startedNodeInformers[cluster]
	r.nodeInformerMu.Unlock()
	k8sClients, err := utils.GetK8sClientFactory(r.clientManager, cluster)
	if err != nil {
		return nil, err
	}
	if started == nil || started != k8sClients || !k8sClients.IsValid() || k8sClients.SharedInformerFactory() == nil {
		return nil, fmt.Errorf("the node informer of cluster %s is not started", cluster)
	}
	nodes := k8sClients.SharedInformerFactory().Core().V1().Nodes()
	if !nodes.Informer().HasSynced() {
		return nil, fmt.Errorf("the node informer of cluster %s has not synced", cluster)
	}
	return nodes.Lister().List(labels.Everything())
}

// externalNodeState returns the state a virtual kubelet node is counted in. Cordoned comes
// first: a cordoned node takes no new work whether it is ready or not, so not_ready counts only
// the nodes that should take work and cannot.
func externalNodeState(node *corev1.Node) string {
	if node.Spec.Unschedulable {
		return rmmetrics.ExternalNodeCordoned
	}
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			return rmmetrics.ExternalNodeReady
		}
	}
	return rmmetrics.ExternalNodeNotReady
}

// externalLeaseEnd reads the lease end of a virtual kubelet node, in unix seconds, from the
// current label or, when that is not set, the legacy one. A value that does not parse is no
// lease.
func externalLeaseEnd(node *corev1.Node) (time.Time, bool) {
	raw := node.Labels[v1.ExternalLeaseEndLabel]
	if raw == "" {
		raw = node.Labels[v1.ExternalLeaseEndLabelLegacy]
	}
	if raw == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

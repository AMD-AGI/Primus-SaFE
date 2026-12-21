/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

// requiredNodeLimit is how many of the nodes a workload must run on are looked up one by one. More of them
// are looked up in one list of the nodes of the cluster.
const requiredNodeLimit = 10

// requiredNodeCheckTimeout bounds the lookup of the required nodes of a new workload.
const requiredNodeCheckTimeout = 5 * time.Second

// requiredNodes is the nodes a workload must run on, and those of them that are not in its cluster.
// complete is true when every one of them was looked up, so that the absent ones are all that are absent.
type requiredNodes struct {
	cluster  string
	names    []string
	absent   []string
	complete bool
}

// requiredNodeNames returns the nodes a workload must run on: the nodes it specifies, when its affinity to
// them is required or not stated. A workload placed on the nodes of an external claim must run on none of
// them, as its pods are confined to the nodes of the claim.
func requiredNodeNames(w *v1.Workload) []string {
	if w == nil {
		return nil
	}
	if state := w.Status.ExternalExecution; state != nil && state.ClaimId != "" &&
		state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return nil
	}
	if affinity, stated := w.Annotations[v1.NodesAffinityAnnotation]; stated && affinity != common.NodesAffinityRequired {
		return nil
	}
	var names []string
	for _, name := range commonworkload.GetSpecifiedNodes(w) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// readRequiredNodes looks up every node a workload must run on in the cluster. Without a client, it returns
// the nodes alone.
func readRequiredNodes(ctx context.Context, clientSet kubernetes.Interface, cluster string, w *v1.Workload) requiredNodes {
	nodes := requiredNodes{names: requiredNodeNames(w)}
	if clientSet == nil || len(nodes.names) == 0 {
		return nodes
	}
	nodes.cluster = cluster
	nodes.complete = true
	var held map[string]bool
	if len(nodes.names) > requiredNodeLimit {
		var err error
		if held, err = clusterNodeNames(ctx, clientSet); err != nil {
			klog.ErrorS(err, "failed to list the nodes of the cluster for the specified nodes", "cluster", cluster)
			nodes.complete = false
			return nodes
		}
	}
	for _, name := range nodes.names {
		present, err := held[name], error(nil)
		if held == nil {
			present, err = nodeInCluster(ctx, clientSet, name)
		}
		if err != nil {
			klog.ErrorS(err, "failed to look up a specified node", "node", name, "cluster", cluster)
			nodes.complete = false
		} else if !present {
			nodes.absent = append(nodes.absent, name)
		}
	}
	return nodes
}

// clusterNodeNames returns the names and the hostnames of the nodes of the cluster.
func clusterNodeNames(ctx context.Context, clientSet kubernetes.Interface) (map[string]bool, error) {
	list, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(list.Items))
	for _, node := range list.Items {
		names[node.Name] = true
		if hostname := node.Labels[v1.K8sHostName]; hostname != "" {
			names[hostname] = true
		}
	}
	return names, nil
}

// nodeInCluster reports whether the cluster has a node of the name, or one that carries it as its hostname.
func nodeInCluster(ctx context.Context, clientSet kubernetes.Interface, name string) (bool, error) {
	_, err := clientSet.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	list, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{v1.K8sHostName: name}.String(),
	})
	if err != nil {
		return false, err
	}
	return len(list.Items) > 0, nil
}

// line states the nodes the workload must run on, and those of them that are not in its cluster.
// It is empty for a workload that must run on no named node.
func (n requiredNodes) line() string {
	if len(n.names) == 0 {
		return ""
	}
	line := "the workload must run on " + nodeWords(n.names) + ", as it specifies"
	if len(n.absent) == 1 {
		line += fmt.Sprintf("; %s is not in cluster %s", n.absent[0], n.cluster)
	} else if len(n.absent) > 1 {
		line += fmt.Sprintf("; %s are not in cluster %s", strings.Join(n.absent, ", "), n.cluster)
	}
	return clipText(line, pendingEvidenceLineLimit)
}

// sentence explains a workload of which no required node is in its cluster: the cause on the first line,
// and how it can start on the line after it. It is empty when one of them is there or was not looked up.
func (n requiredNodes) sentence() string {
	if !n.complete || len(n.names) == 0 || len(n.absent) != len(n.names) {
		return ""
	}
	if len(n.names) == 1 {
		return fmt.Sprintf("It cannot start: it must run on %s, which is not in cluster %s.\n"+
			"It starts only if a node of that name joins the cluster; otherwise create it again without a specified node, "+
			"or with one that is in the cluster.", nodeWords(n.names), n.cluster)
	}
	return fmt.Sprintf("It cannot start: it must run on %s, none of which is in cluster %s.\n"+
		"It starts only if a node of one of those names joins the cluster; otherwise create it again without specified nodes, "+
		"or with ones that are in the cluster.", nodeWords(n.names), n.cluster)
}

// nodeWords names one node, or several of which any one serves.
func nodeWords(names []string) string {
	if len(names) == 1 {
		return "node " + names[0]
	}
	return "one of nodes " + strings.Join(names, ", ")
}

// requiredNodesReason explains a Pending workload of which no required node is in its cluster, without a
// summary. It is empty for any other workload.
func (h *Handler) requiredNodesReason(ctx context.Context, w *v1.Workload) string {
	if w.Status.Phase != v1.WorkloadPending || len(requiredNodeNames(w)) == 0 {
		return ""
	}
	return readRequiredNodes(ctx, h.dataPlaneClientSet(w), v1.GetClusterId(w), w).sentence()
}

// requiredNodeLines states the nodes the workload must run on as one evidence line, or none.
func (h *Handler) requiredNodeLines(ctx context.Context, w *v1.Workload) []string {
	if line := readRequiredNodes(ctx, h.dataPlaneClientSet(w), v1.GetClusterId(w), w).line(); line != "" {
		return []string{line}
	}
	return nil
}

// refusal rejects the creation of a workload that must run on a node that is not in its cluster.
// It is nil when every node that was looked up is there.
func (n requiredNodes) refusal() error {
	switch len(n.absent) {
	case 0:
		return nil
	case 1:
		return commonerrors.NewBadRequest(fmt.Sprintf(
			"the specified node %s is not in cluster %s: remove it or choose a node that is in the cluster", n.absent[0], n.cluster))
	}
	return commonerrors.NewBadRequest(fmt.Sprintf(
		"the specified nodes %s are not in cluster %s: remove them or choose nodes that are in the cluster",
		strings.Join(n.absent, ", "), n.cluster))
}

// checkRequiredNodes rejects a new workload that must run on a node that is not in its cluster: the cluster
// it names, else the cluster of its workspace. A cluster or a node that cannot be looked up, or is not
// looked up in time, rejects nothing.
func (h *Handler) checkRequiredNodes(ctx context.Context, w *v1.Workload) error {
	if len(requiredNodeNames(w)) == 0 || h.clientManager == nil {
		return nil
	}
	cluster := v1.GetClusterId(w)
	if cluster == "" {
		workspace, err := h.getAdminWorkspace(ctx, w.Spec.Workspace)
		if err != nil {
			return nil
		}
		cluster = workspace.Spec.Cluster
	}
	factory, err := commonutils.GetK8sClientFactory(h.clientManager, cluster)
	if err != nil {
		klog.ErrorS(err, "failed to get data plane client for the specified nodes", "cluster", cluster, "workload", w.Name)
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, requiredNodeCheckTimeout)
	defer cancel()
	return readRequiredNodes(ctx, factory.ClientSet(), cluster, w).refusal()
}

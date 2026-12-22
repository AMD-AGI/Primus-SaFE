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
)

// requiredNodeLimit is how many of the nodes a workload must run on are looked up one by one. More of them
// are looked up in one list of the nodes of the cluster.
const requiredNodeLimit = 10

// requiredNodeCheckTimeout bounds the lookup of the required nodes of a new workload.
const requiredNodeCheckTimeout = 5 * time.Second

// requiredNodes is the nodes a workload must run on, and those of them that are not in its cluster.
// others are the nodes that only one of its two node labels names: no pod runs on them, and absent holds
// those of them that are not in the cluster as well.
// complete is true when every node it must run on was looked up, so that the absent ones of them are all
// that are absent.
type requiredNodes struct {
	cluster  string
	names    []string
	others   []string
	absent   []string
	complete bool
}

// requiredNodeNames returns the nodes a workload must run on: the nodes it specifies, when its affinity to
// them is required or not stated. A workload that names nodes both as specified nodes and in its hostname
// label must run on a node that both name, and others are the nodes that only one of them names.
// A workload placed on the nodes of an external claim must run on none of them, as its pods are confined
// to the nodes of the claim.
func requiredNodeNames(w *v1.Workload) (names, others []string) {
	if w == nil {
		return nil, nil
	}
	if state := w.Status.ExternalExecution; state != nil && state.ClaimId != "" &&
		state.PlacementMode != v1.ExternalPlacementKubeScheduler {
		return nil, nil
	}
	if affinity, stated := w.Annotations[v1.NodesAffinityAnnotation]; stated && affinity != common.NodesAffinityRequired {
		return nil, nil
	}
	specified := nodeNamesOf(w.Spec.CustomerLabels[common.SpecifiedNodes])
	hostnames := nodeNamesOf(w.Spec.CustomerLabels[v1.K8sHostName])
	if len(specified) == 0 || len(hostnames) == 0 {
		return append(specified, hostnames...), nil
	}
	for _, name := range specified {
		if slices.Contains(hostnames, name) {
			names = append(names, name)
		} else {
			others = append(others, name)
		}
	}
	for _, name := range hostnames {
		if !slices.Contains(specified, name) {
			others = append(others, name)
		}
	}
	return names, others
}

// nodeNamesOf returns the distinct node names of the value of a node label.
func nodeNamesOf(value string) []string {
	var names []string
	for _, name := range strings.Fields(value) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// disjoint reports a workload whose two node labels name no node in common.
func (n requiredNodes) disjoint() bool {
	return len(n.names) == 0 && len(n.others) > 0
}

// absentNames returns the nodes the workload must run on that are not in its cluster.
func (n requiredNodes) absentNames() []string {
	var absent []string
	for _, name := range n.absent {
		if slices.Contains(n.names, name) {
			absent = append(absent, name)
		}
	}
	return absent
}

// readRequiredNodes looks up every node a workload must run on in the cluster. Without a client, it returns
// the nodes alone.
func readRequiredNodes(ctx context.Context, clientSet kubernetes.Interface, cluster string, w *v1.Workload) requiredNodes {
	names, others := requiredNodeNames(w)
	nodes := requiredNodes{names: names, others: others}
	all := slices.Concat(names, others)
	if clientSet == nil || len(all) == 0 {
		return nodes
	}
	nodes.cluster = cluster
	nodes.complete = true
	var held map[string]bool
	if len(all) > requiredNodeLimit {
		var err error
		if held, err = clusterNodeNames(ctx, clientSet); err != nil {
			klog.ErrorS(err, "failed to list the nodes of the cluster for the specified nodes", "cluster", cluster)
			nodes.complete = false
			return nodes
		}
	}
	for _, name := range all {
		present, err := held[name], error(nil)
		if held == nil {
			present, err = nodeInCluster(ctx, clientSet, name)
		}
		if err != nil {
			klog.ErrorS(err, "failed to look up a specified node", "node", name, "cluster", cluster)
			nodes.complete = nodes.complete && !slices.Contains(names, name)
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
	if n.disjoint() {
		return "the workload must run on a node that both its specified nodes and its " + v1.K8sHostName +
			" label name: they name no node in common"
	}
	if len(n.names) == 0 {
		return ""
	}
	line := "the workload must run on " + nodeWords(n.names) + ", as it specifies"
	if absent := n.absentNames(); len(absent) == 1 {
		line += fmt.Sprintf("; %s is not in cluster %s", absent[0], n.cluster)
	} else if len(absent) > 1 {
		line += fmt.Sprintf("; %s are not in cluster %s", strings.Join(absent, ", "), n.cluster)
	}
	return clipText(line, pendingEvidenceLineLimit)
}

// sentence explains a workload of which no required node is in its cluster, or whose two node labels name
// no node in common: the cause on the first line, and how it can start on the line after it. It is empty
// when one of its required nodes is there or was not looked up.
func (n requiredNodes) sentence() string {
	if n.disjoint() {
		return "It cannot start: it must run on a node that both its specified nodes and its " + v1.K8sHostName +
			" label name, and they name no node in common.\n" +
			"Create it again with a node that both name, or without one of the two."
	}
	if !n.complete || len(n.names) == 0 || len(n.absentNames()) != len(n.names) {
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

// requiredNodesReason explains a Pending workload of which no required node is in its cluster, or whose two
// node labels name no node in common, without a summary. It is empty for any other workload.
func (h *Handler) requiredNodesReason(ctx context.Context, w *v1.Workload) string {
	if w.Status.Phase != v1.WorkloadPending {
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

// refusal rejects the creation of a workload whose two node labels name no node in common, or that names
// a required node that is not in its cluster. It is nil when every node that was looked up is there.
func (n requiredNodes) refusal() error {
	if n.disjoint() {
		return commonerrors.NewBadRequest("the specified nodes and the " + v1.K8sHostName +
			" label name no node in common: name a node in both, or remove one of the two")
	}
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

// checkRequiredNodes rejects a new workload whose two node labels name no node in common, or that names a
// required node that is not in its cluster: the cluster it names, else the cluster of its workspace.
// A cluster or a node that cannot be looked up, or is not looked up in time, rejects nothing.
func (h *Handler) checkRequiredNodes(ctx context.Context, w *v1.Workload) error {
	if err := readRequiredNodes(ctx, nil, "", w).refusal(); err != nil || h.clientManager == nil {
		return err
	}
	if names, _ := requiredNodeNames(w); len(names) == 0 {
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

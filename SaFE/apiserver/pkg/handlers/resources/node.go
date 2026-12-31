/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/usage"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/concurrent"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// CreateNode handles the creation of a new node resource.
// It authorizes the request, parses the request body, generates a node object,
// and creates it in the system. Returns the created node ID on success.
func (h *Handler) CreateNode(c *gin.Context) {
	handle(c, h.createNode)
}

// ListNode handles listing nodes based on query parameters.
// Supports filtering, pagination, and brief response formats.
// Returns a list of nodes that match the query criteria.
func (h *Handler) ListNode(c *gin.Context) {
	handle(c, h.listNode)
}

// ExportNode handles exporting nodes based on query parameters.
// Supports filtering and exporting in various formats.
// Returns an exported file containing the nodes that match the query criteria.
func (h *Handler) ExportNode(c *gin.Context) {
	h.ExportNodeByQuery(c)
}

// GetNode retrieves detailed information about a specific node.
// Authorizes access to the node and returns comprehensive node details
// including resource usage and workload information.
func (h *Handler) GetNode(c *gin.Context) {
	handle(c, h.getNode)
}

// PatchNode handles partial updates to a node resource.
// Authorizes the request, parses update parameters, and applies changes
// to the specified node with conflict retry logic.
func (h *Handler) PatchNode(c *gin.Context) {
	handle(c, h.patchNode)
}

// DeleteNode handles deletion of a node resource.
// Ensures the node is not bound to a cluster and authorizes the deletion
// before removing the node from the system.
func (h *Handler) DeleteNode(c *gin.Context) {
	handle(c, h.deleteNode)
}

// GetNodePodLog retrieves logs from the pod associated with a node's management operations.
// Authorizes access and fetches logs from the most recent management pod for the node.
func (h *Handler) GetNodePodLog(c *gin.Context) {
	handle(c, h.getNodePodLog)
}

// ListNodeRebootLog retrieves reboot logs from the node's management operations.
func (h *Handler) ListNodeRebootLog(c *gin.Context) {
	handle(c, h.listNodeRebootLog)
}

// DeleteNodes handles batch deleting of multiple nodes.
func (h *Handler) DeleteNodes(c *gin.Context) {
	handle(c, h.deleteNodes)
}

// RetryNodes handles batch retrying node management operations (single or multiple nodes).
// It deletes up/down pods for specified nodes and lets the controller handle the retry.
func (h *Handler) RetryNodes(c *gin.Context) {
	handle(c, h.retryNodes)
}

// retryNodes implements the batch retry logic for node operations.
// It deletes all up/down pods associated with each node and lets the controller
// automatically recreate them based on the node's Spec.Cluster value.
func (h *Handler) retryNodes(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()

	// Get user information for authorization
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(ctx, requestUser)

	req := &view.RetryNodesRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, commonerrors.NewBadRequest("failed to parse request: " + err.Error())
	}

	if len(req.NodeIds) == 0 {
		return nil, commonerrors.NewBadRequest("nodeIds cannot be empty")
	}

	response := &view.RetryNodesResponse{
		TotalCount:   len(req.NodeIds),
		SuccessCount: 0,
		SuccessNodes: make([]view.RetrySuccessNode, 0),
		FailedNodes:  make([]view.RetryFailedNode, 0),
	}

	for _, nodeName := range req.NodeIds {
		// Authorize node access
		if err := h.authorizeNodeChange(ctx, nodeName, v1.UpdateVerb, requestUser, roles); err != nil {
			klog.ErrorS(err, "authorization failed for node retry", "node", nodeName)
			response.FailedNodes = append(response.FailedNodes, view.RetryFailedNode{
				NodeId: nodeName,
				Error:  err.Error(),
			})
			continue
		}

		// Retry re-runs host provisioning, which a virtual node has none of.
		if err := h.rejectExternalNodeByName(ctx, nodeName); err != nil {
			response.FailedNodes = append(response.FailedNodes, view.RetryFailedNode{
				NodeId: nodeName,
				Error:  err.Error(),
			})
			continue
		}

		// Delete all up/down pods for this node and get pod info
		podInfo, err := h.deleteNodeManagementPods(ctx, nodeName)
		if err != nil {
			klog.ErrorS(err, "failed to delete pods for node retry", "node", nodeName)
			response.FailedNodes = append(response.FailedNodes, view.RetryFailedNode{
				NodeId: nodeName,
				Error:  err.Error(),
			})
			continue
		}
		response.SuccessCount++
		response.SuccessNodes = append(response.SuccessNodes, view.RetrySuccessNode{
			NodeId:      nodeName,
			HasPods:     len(podInfo.deleted) > 0,
			PodsDeleted: podInfo.deleted,
		})
		klog.Infof("retry initiated for node %s (deleted %d pods)", nodeName, len(podInfo.deleted))
	}

	return response, nil
}

// rejectExternalNodeMutation refuses a change to a node an external capacity provider owns.
//
// The object is the provider's own record of an allocation it is accounting for. This API
// cannot hand the allocation back, stop the tasks running on it, or tell the provider that
// its record no longer matches, so editing or removing the node here would only leave the
// two sides disagreeing about what exists. The provider withdraws the node itself when it
// releases the allocation.
// It keys off the declared lifecycle rather than a complete reference, so a request that
// asks for the external mode without one is refused here instead of being carried further
// by code that reads the reference.
func rejectExternalNodeMutation(node *v1.Node) error {
	if node == nil || !node.DeclaresExternalLifecycle() {
		return nil
	}
	provider := "unknown"
	if node.Spec.ExternalRef != nil {
		provider = node.Spec.ExternalRef.Provider
	}
	return commonerrors.NewForbidden(fmt.Sprintf(
		"node %s is owned by external capacity provider %q and cannot be created, changed or deleted through this API",
		node.Name, provider))
}

// rejectExternalNodeByName is the same guard for call sites that hold only a name.
func (h *Handler) rejectExternalNodeByName(ctx context.Context, name string) error {
	node, err := h.getAdminNode(ctx, name)
	if err != nil {
		return err
	}
	return rejectExternalNodeMutation(node)
}

// authorizeNodeChange checks whether the user may change a node: update it (taints, labels,
// flavor, template, address), re-run its provisioning, or delete it. roles may be nil, in which
// case they are looked up.
//
// The check names neither the node's workspace nor its owner, so a rule granted to the members
// of a workspace or to the owner of a resource does not match: only a role that grants the verb
// on nodes outright does, which among the built-in roles is system-admin. A node is a machine
// of the platform. The workspace it is assigned to runs work on it, but the same machine can
// host other workspaces' pods and the platform's own services, and a taint or label set here is
// applied to the Kubernetes node they all run on. Members still read the nodes of their
// workspaces; reads are checked against the workspace as before.
func (h *Handler) authorizeNodeChange(ctx context.Context, nodeName string, verb v1.RoleVerb, user *v1.User, roles []*v1.Role) error {
	return h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		ResourceKind: v1.NodeKind,
		ResourceName: nodeName,
		Verb:         verb,
		User:         user,
		Roles:        roles,
	})
}

// podDeleteResult holds information about deleted pods
type podDeleteResult struct {
	deleted []string
}

// deleteNodeManagementPods deletes all up/down pods associated with a node.
// It uses label selector: primus-safe.cluster.manage.node=<nodeName> AND action in (up, down)
// Returns information about pods found and deleted.
func (h *Handler) deleteNodeManagementPods(ctx context.Context, nodeName string) (*podDeleteResult, error) {
	// Build label selector:
	// primus-safe.cluster.manage.node=<nodeName> AND primus-safe.cluster.manage.action in (up, down)
	selector := labels.NewSelector()

	// Node name exact match
	nodeReq, err := labels.NewRequirement(v1.ClusterManageNodeLabel, selection.Equals, []string{nodeName})
	if err != nil {
		return nil, fmt.Errorf("failed to create node label requirement: %w", err)
	}
	selector = selector.Add(*nodeReq)

	// Action in (up, down)
	actionReq, err := labels.NewRequirement(v1.ClusterManageActionLabel, selection.In,
		[]string{string(v1.ClusterScaleUpAction), string(v1.ClusterScaleDownAction)})
	if err != nil {
		return nil, fmt.Errorf("failed to create action label requirement: %w", err)
	}
	selector = selector.Add(*actionReq)

	podList := &corev1.PodList{}
	if err := h.List(ctx, podList,
		client.InNamespace(common.PrimusSafeNamespace),
		client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("failed to list pods: %w", err)
	}

	result := &podDeleteResult{
		deleted: make([]string, 0, len(podList.Items)),
	}

	for _, pod := range podList.Items {
		podName := pod.Name
		if err := h.Delete(ctx, &pod); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("failed to delete pod %s: %w", podName, err)
		}
		result.deleted = append(result.deleted, podName)
		klog.Infof("deleted pod %s for node retry", podName)
	}

	return result, nil
}

// createNode implements the node creation logic.
// Validates the request, generates a node object with specified parameters,
// and persists it in the system.
func (h *Handler) createNode(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.NodeKind,
		Verb:         v1.CreateVerb,
		User:         requestUser,
	}); err != nil {
		return nil, err
	}

	req := &view.CreateNodeRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request")
		return nil, commonerrors.NewBadRequest(err.Error())
	}

	node, err := h.generateNode(c.Request.Context(), requestUser, req, body)
	if err != nil {
		klog.ErrorS(err, "failed to generate node")
		return nil, err
	}
	// Checked on the built object rather than the request, so the guard holds whatever the
	// request shape grows into. Virtual nodes are registered by the provider's own identity
	// against an allocation it holds; one created here would stand for no capacity at all.
	if err = rejectExternalNodeMutation(node); err != nil {
		return nil, err
	}
	if err = h.Create(c.Request.Context(), node); err != nil {
		klog.ErrorS(err, "failed to create node")
		return nil, err
	}
	klog.Infof("created node %s", node.Name)
	return &view.CreateNodeResponse{
		NodeId: node.Name,
	}, nil
}

// listNode implements the node listing logic.
// Parses query parameters, retrieves matching nodes, and builds
// either a brief or detailed response based on the query.
func (h *Handler) listNode(c *gin.Context) (interface{}, error) {
	query, err := parseListNodeQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		return nil, err
	}
	ctx := c.Request.Context()
	totalCount, nodes, allUsedResource, err := h.listNodeByQuery(c, query)
	if err != nil {
		return nil, err
	}
	if query.Brief {
		return buildListNodeBriefResponse(totalCount, nodes)
	}
	own, err := h.accessController.OwnWorkloadsOnly(c)
	if err != nil {
		return nil, err
	}
	resp, err := h.buildListNodeResponse(ctx, query, totalCount, nodes, allUsedResource)
	if list, ok := resp.(*view.ListNodeResponse); ok {
		for i := range list.Items {
			list.Items[i].Workloads = workloadsOf(own, list.Items[i].Workloads)
		}
	}
	return resp, err
}

// workloadsOf returns the workloads of the owner, and all of them when owner is empty.
func workloadsOf(owner string, workloads []view.WorkloadInfo) []view.WorkloadInfo {
	return slices.DeleteFunc(workloads, func(w view.WorkloadInfo) bool { return owner != "" && w.OwnerId != owner })
}

// ExportNodeToCSV writes the node information to a CSV file using the provided writer (file or response stream).
func ExportNodeToCSV(nodes *view.ListNodeResponse, writer io.Writer) error {
	w := csv.NewWriter(writer)

	if err := w.Write([]string{
		"id", "internalIP", "workspace", "cluster", "available", "status",
		"gpu(available/total)", "cpu(available/total)", "controlPlane",
	}); err != nil {
		klog.ErrorS(err, "failed to write csv header")
		return err
	}

	for _, node := range nodes.Items {
		var gpuAvail, gpuTotal int64
		var cpuAvail, cpuTotal int64

		if node.AvailResources != nil {
			gpuAvail = node.AvailResources["amd.com/gpu"]
			cpuAvail = node.AvailResources["cpu"]
		}
		if node.TotalResources != nil {
			gpuTotal = node.TotalResources["amd.com/gpu"]
			cpuTotal = node.TotalResources["cpu"]
		}

		record := []string{
			node.NodeId,
			node.InternalIP,
			node.Workspace.Name,
			node.ClusterId,
			fmt.Sprintf("%t", node.Available),
			node.Phase,
			fmt.Sprintf("\t%d/%d", gpuAvail, gpuTotal),
			fmt.Sprintf("\t%d/%d", cpuAvail, cpuTotal),
			fmt.Sprintf("%t", node.IsControlPlane),
		}

		if err := w.Write(record); err != nil {
			klog.ErrorS(err, "failed to write csv record", "node", node.NodeId)
			return err
		}
	}
	w.Flush()

	if err := w.Error(); err != nil {
		klog.ErrorS(err, "csv writer flush error")
		return err
	}

	return nil
}

// ExportNodeByQuery can export nodes based on the provided query parameteres.
func (h *Handler) ExportNodeByQuery(c *gin.Context) {
	query, err := parseListNodeQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		apiutils.AbortWithApiError(c, err)
		return
	}
	ctx := c.Request.Context()
	query.Limit = -1 // Don't need limit.
	totalCount, nodes, allUsedResource, err := h.listNodeByQuery(c, query)
	if err != nil {
		klog.ErrorS(err, "failed to query node")
		apiutils.AbortWithApiError(c, err)
		return
	}
	result, err := h.buildListNodeResponse(ctx, query, totalCount, nodes, allUsedResource)
	if err != nil {
		klog.ErrorS(err, "failed to build node list")
		apiutils.AbortWithApiError(c, err)
		return
	}
	res, _ := result.(*view.ListNodeResponse) //Don't use brief, so struct is ListNodeResponse
	filename := fmt.Sprintf("node_list_%s.csv", time.Now().Format("20060102_150405"))
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	c.Header("Content-Type", "text/csv; charset=utf-8")
	if err := ExportNodeToCSV(res, c.Writer); err != nil {
		klog.ErrorS(err, "failed to export node to CSV")
		apiutils.AbortWithApiError(c, err)
		return
	}
}

// listNodeByQuery retrieves nodes based on the provided query parameters.
// Applies filtering, authorization checks, and pagination to return
// a list of nodes that match the criteria.
func (h *Handler) listNodeByQuery(c *gin.Context, query *view.ListNodeRequest) (int, []*v1.Node, map[string]*resourceInfo, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return 0, nil, nil, err
	}

	labelSelector, err := buildNodeLabelSelector(query)
	if err != nil {
		return 0, nil, nil, err
	}
	var nodeList []v1.Node
	ctx := c.Request.Context()
	if query.NodeId == nil {
		nodeList, err = h.getAdminNodes(ctx, labelSelector)
		if err != nil {
			return 0, nil, nil, err
		}
	} else {
		// If a nodeId is provided, you can directly get it to save time.
		node, err := h.getAdminNode(ctx, *query.NodeId)
		if err != nil {
			return 0, nil, nil, err
		}
		nodeLabels := labels.Set(node.Labels)
		if !labelSelector.Matches(nodeLabels) {
			return 0, nil, nil, nil
		}
		nodeList = append(nodeList, *node)
	}

	roles := h.accessController.GetRoles(ctx, requestUser)
	nodes := make([]*v1.Node, 0, len(nodeList))
	var phases []string
	if query.Phase != nil {
		phases = strings.Split(string(*query.Phase), ",")
	}

	for i, n := range nodeList {
		if err = h.accessController.Authorize(authority.AccessInput{
			Context:    ctx,
			Resource:   &n,
			Verb:       v1.ListVerb,
			Workspaces: []string{query.GetWorkspaceId()},
			User:       requestUser,
			Roles:      roles,
		}); err != nil {
			continue
		}
		// Search by name or IP address (case-insensitive partial match)
		if query.Search != nil && *query.Search != "" {
			searchLower := strings.ToLower(*query.Search)
			nameLower := strings.ToLower(n.Name)
			privateIP := n.Spec.PrivateIP
			if !strings.Contains(nameLower, searchLower) && !strings.Contains(privateIP, *query.Search) {
				continue
			}
		}
		if query.Available != nil {
			isAvailable, _ := n.CheckAvailable(false)
			if *query.Available != isAvailable {
				continue
			}
		}
		if query.IsAddonsInstalled != nil {
			if *query.IsAddonsInstalled != v1.IsNodeTemplateInstalled(&n) {
				continue
			}
		}
		if query.Phase != nil {
			if !slice.Contains(phases, string(n.GetPhase())) {
				continue
			}
		}
		// The workspace filter is answered by the claim, not by the label the List selected
		// on -- see commonnodes.FilterUnclaimedNode. The label mirrors Node.Spec.Workspace
		// through the data plane and lags it by a round trip, so for as long as that takes,
		// the label alone answers both halves of the question wrong: a node another
		// workspace has since taken still lists under the old one, and a node just claimed
		// still lists as unassigned -- the answer an operator is most likely to act on, by
		// handing out a machine that is no longer free.
		//
		// It costs visibility in one narrow window: a node whose claim has landed and whose
		// label has not appears under neither its new workspace (the List cannot select it)
		// nor the unassigned filter. It is still in the unfiltered and cluster-filtered
		// lists. Between a node briefly missing from a filtered view and a node advertised
		// as free while somebody else runs on it, only one of the two gets acted on.
		if query.WorkspaceId != nil && n.GetSpecWorkspace() != *query.WorkspaceId {
			continue
		}
		nodes = append(nodes, &nodeList[i])
	}
	totalCount := len(nodes)
	if totalCount == 0 {
		return 0, nil, nil, nil
	}

	var allUsedResource map[string]*resourceInfo
	if isNodeResourceSort(query.SortBy) {
		allUsedResource, err = h.getAllUsedResourcePerNode(ctx, query)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	if totalCount > 1 {
		if err = h.sortNodes(ctx, query, nodes, allUsedResource); err != nil {
			return 0, nil, nil, err
		}
	}

	if query.Limit >= 0 {
		start := query.Offset
		end := start + query.Limit
		if start > totalCount {
			return totalCount, nil, allUsedResource, nil
		}
		if end > totalCount {
			end = totalCount
		}
		return totalCount, nodes[start:end], allUsedResource, nil
	}
	return totalCount, nodes, allUsedResource, nil
}

func (h *Handler) sortNodes(ctx context.Context, query *view.ListNodeRequest, nodes []*v1.Node, usedResources map[string]*resourceInfo) error {
	sortBy := strings.TrimSpace(query.SortBy)
	desc := query.Order == "desc" || query.Order == "descending"
	if sortBy == "" || sortBy == "nodeId" || sortBy == "name" {
		sort.Slice(nodes, func(i, j int) bool {
			if desc {
				return nodes[i].Name > nodes[j].Name
			}
			return nodes[i].Name < nodes[j].Name
		})
		return nil
	}

	resourceName := corev1.ResourceName(sortBy)
	workspaceFlavors := make(map[string]string)
	resolveWorkspaceFlavor := func(workspaceId string) string {
		if workspaceId == "" {
			return ""
		}
		if flavor, ok := workspaceFlavors[workspaceId]; ok {
			return flavor
		}
		flavor := ""
		if workspace, wsErr := h.getAdminWorkspace(ctx, workspaceId); wsErr == nil {
			flavor = workspace.Spec.NodeFlavor
		}
		workspaceFlavors[workspaceId] = flavor
		return flavor
	}
	resourceValue := func(node *v1.Node) int64 {
		avail := quantity.GetAvailableResource(node.Status.Resources)
		if used := usedResources[node.Name]; used != nil && len(used.resource) > 0 {
			avail = quantity.SubResource(avail, used.resource)
		}
		if !nodeContributesAvailable(node, resolveWorkspaceFlavor(v1.GetWorkspaceId(node))) {
			avail = quantity.MultiResource(node.Status.Resources, 0)
		}
		quantityValue := quantity.NonNegative(avail)[resourceName]
		return quantityValue.Value()
	}
	sort.Slice(nodes, func(i, j int) bool {
		iv, jv := resourceValue(nodes[i]), resourceValue(nodes[j])
		if iv == jv {
			return nodes[i].Name < nodes[j].Name
		}
		if desc {
			return iv > jv
		}
		return iv < jv
	})
	return nil
}

func isNodeResourceSort(sortBy string) bool {
	switch sortBy {
	case string(common.AmdGpu), "cpu", "memory", "ephemeral-storage", "rdma/hca":
		return true
	default:
		return false
	}
}

func validateNodeSortBy(sortBy string) error {
	switch sortBy {
	case "", "nodeId", "name", string(common.AmdGpu), "cpu", "memory", "ephemeral-storage", "rdma/hca":
		return nil
	default:
		return commonerrors.NewBadRequest(fmt.Sprintf("unsupported sortBy %q", sortBy))
	}
}

func (h *Handler) getAdminNodes(ctx context.Context, labelSelector labels.Selector) ([]v1.Node, error) {
	nodeList := &v1.NodeList{}
	if err := h.List(ctx, nodeList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		klog.ErrorS(err, "failed to list nodes")
		return nil, err
	}
	return nodeList.Items, nil
}

// buildListNodeBriefResponse constructs a simplified response for node listings.
// Provides basic node information to improve performance when full details are not needed.
func buildListNodeBriefResponse(totalCount int, nodes []*v1.Node) (interface{}, error) {
	result := &view.ListNodeBriefResponse{
		TotalCount: totalCount,
	}
	for _, n := range nodes {
		result.Items = append(result.Items, convertToNodeBriefResponse(n))
	}
	return result, nil
}

// buildListNodeResponse constructs a detailed response for node listings.
// Includes comprehensive node information with resource usage and workspace details.
func (h *Handler) buildListNodeResponse(ctx context.Context,
	query *view.ListNodeRequest, totalCount int, nodes []*v1.Node, allUsedResource map[string]*resourceInfo) (interface{}, error) {
	var err error
	if allUsedResource == nil {
		allUsedResource, err = h.getAllUsedResourcePerNode(ctx, query)
		if err != nil {
			return nil, err
		}
	}

	// Get GPU utilization from node_statistic table
	clusterId := query.GetClusterId()
	klog.V(4).Infof("Fetching GPU utilization for cluster: %q, node count: %d", clusterId, len(nodes))
	nodeGpuUtilization, err := h.getNodeGpuUtilization(ctx, clusterId, nodes)
	if err != nil {
		klog.ErrorS(err, "failed to get node GPU utilization from node_statistic", "clusterId", clusterId)
		// Don't fail the entire request, just log the error
		nodeGpuUtilization = make(map[string]float64)
	}
	klog.V(4).Infof("Retrieved GPU utilization for %d nodes", len(nodeGpuUtilization))

	result := &view.ListNodeResponse{
		TotalCount: totalCount,
	}
	// Cache each workspace's node flavor so abnormal / flavor-mismatched nodes
	// report zero available, consistent with the workspace available quota,
	// without re-fetching the same workspace per node.
	workspaceFlavors := make(map[string]string)
	resolveWorkspaceFlavor := func(workspaceId string) string {
		if workspaceId == "" {
			return ""
		}
		if flavor, ok := workspaceFlavors[workspaceId]; ok {
			return flavor
		}
		flavor := ""
		if workspace, wsErr := h.getAdminWorkspace(ctx, workspaceId); wsErr == nil {
			flavor = workspace.Spec.NodeFlavor
		}
		workspaceFlavors[workspaceId] = flavor
		return flavor
	}
	for i, n := range nodes {
		var item view.NodeResponseItem
		usedResource, _ := allUsedResource[n.Name]
		contributesAvail := nodeContributesAvailable(n, resolveWorkspaceFlavor(v1.GetWorkspaceId(n)))
		item = cvtToNodeResponseItem(n, usedResource, contributesAvail)

		// Add GPU utilization from node_statistic if available
		if gpuUtil, ok := nodeGpuUtilization[n.Name]; ok {
			item.GpuUtilization = &gpuUtil
			klog.V(5).Infof("Node %s: GPU utilization = %.2f%%", n.Name, gpuUtil)
		} else {
			klog.V(5).Infof("Node %s: GPU utilization not found in map (map size: %d)", n.Name, len(nodeGpuUtilization))
		}

		if item.Workspace.Id != "" {
			if i > 0 && item.Workspace.Id == result.Items[i-1].Workspace.Id {
				item.Workspace.Name = result.Items[i-1].Workspace.Name
			} else if item.Workspace.Name, err = h.getWorkspaceDisplayName(ctx, item.Workspace.Id); err != nil {
				klog.ErrorS(err, "failed to get workspace display name", "workspaceId", item.Workspace.Id)
			}
		}
		result.Items = append(result.Items, item)
	}
	return result, nil
}

// getNode implements the logic for retrieving a single node's detailed information.
// Authorizes access, retrieves the node, and includes resource usage data.
func (h *Handler) getNode(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	node, err := h.getAdminNode(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   node,
		Verb:       v1.GetVerb,
		Workspaces: []string{v1.GetWorkspaceId(node)},
		UserId:     c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}

	usedResource, err := h.getUsedResource(ctx, node)
	if err != nil {
		klog.ErrorS(err, "failed to get used resource", "node", node.Name)
		return nil, err
	}
	// Resolve the node's workspace flavor so an abnormal or flavor-mismatched
	// node reports zero available, consistent with the workspace quota.
	workspaceFlavor := ""
	if workspaceId := v1.GetWorkspaceId(node); workspaceId != "" {
		if workspace, wsErr := h.getAdminWorkspace(ctx, workspaceId); wsErr == nil {
			workspaceFlavor = workspace.Spec.NodeFlavor
		}
	}
	result := cvtToGetNodeResponse(node, usedResource, nodeContributesAvailable(node, workspaceFlavor))
	flavorID := node.GetSpecNodeFlavor()
	if flavorID == "" {
		flavorID = result.FlavorId
	}
	if flavorID != "" {
		if flavor, err := h.getAdminNodeFlavor(ctx, flavorID); err == nil && flavor.Spec.Gpu != nil {
			result.GPUCounts.Expected = pointer.Int64(flavor.Spec.Gpu.Quantity.Value())
		}
	}
	own, err := h.accessController.OwnWorkloadsOnly(c)
	if err != nil {
		return nil, err
	}
	result.Workloads = workloadsOf(own, result.Workloads)
	if result.Workspace.Id != "" {
		if result.Workspace.Name, err = h.getWorkspaceDisplayName(ctx, result.Workspace.Id); err != nil {
			klog.ErrorS(err, "failed to get workspace display name", "workspaceId", result.Workspace.Id)
		}
	}
	return result, nil
}

// patchNode implements partial update logic for a node.
// Applies specified changes with conflict resolution and retry mechanisms.
func (h *Handler) patchNode(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	nodeId := c.GetString(common.Name)
	node, err := h.getAdminNode(ctx, nodeId)
	if err != nil {
		return nil, err
	}
	if err = rejectExternalNodeMutation(node); err != nil {
		return nil, err
	}
	if err = h.authorizeNodeChange(ctx, node.Name, v1.UpdateVerb, requestUser, nil); err != nil {
		return nil, err
	}

	req := &view.PatchNodeRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}

	if err = backoff.ConflictRetry(func() error {
		shouldUpdate, innerErr := h.applyNodePatch(ctx, node, req, c.GetString(common.UserName))
		if innerErr != nil || !shouldUpdate {
			return innerErr
		}
		innerErr = h.Update(ctx, node)
		if apierrors.IsConflict(innerErr) {
			h.getAdminNode(ctx, nodeId)
		}
		return innerErr
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update node", "name", node.Name)
		return nil, err
	}
	klog.Infof("update node, name: %s, request: %v. user: %s/%s",
		node.Name, *req, c.GetString(common.UserName), c.GetString(common.UserId))
	return nil, nil
}

// deleteNode implements node deletion logic.
// Ensures the node is not bound to a cluster and removes it from the system.
func (h *Handler) deleteNode(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	name := c.GetString(common.Name)
	isForce := c.Query("force") == "true"
	return h.deleteNodeImpl(c, name, requestUser, roles, isForce)
}

func (h *Handler) deleteNodeImpl(c *gin.Context, name string, requestUser *v1.User, roles []*v1.Role, isForce bool) (interface{}, error) {
	ctx := c.Request.Context()
	node, err := h.getAdminNode(ctx, name)
	if err != nil {
		return nil, err
	}
	// Guards the batch path too, which routes every node through here.
	if err = rejectExternalNodeMutation(node); err != nil {
		return nil, err
	}
	if err = h.authorizeNodeChange(ctx, node.Name, v1.DeleteVerb, requestUser, roles); err != nil {
		return nil, err
	}

	if v1.GetClusterId(node) != "" && !isForce {
		cluster, _ := h.getAdminCluster(ctx, v1.GetClusterId(node))
		if cluster != nil {
			return nil, commonerrors.NewConflict(
				fmt.Sprintf("The node is bound to cluster %s and needs to be unmanaged first", v1.GetClusterId(node)))
		}
	}
	if node.GetSpecWorkspace() != "" {
		if err = h.removeNodesFromWorkspace(c, []string{node.Name}, isForce); err != nil {
			return nil, err
		}
	}
	if err = h.Delete(ctx, node); err != nil {
		klog.ErrorS(err, "failed to delete node")
		return nil, err
	}
	klog.Infof("delete node %s", node.Name)
	return nil, nil
}

// getNodePodLog implements the logic for retrieving node management pod logs.
// Finds the relevant pod and returns its logs in a structured format.
func (h *Handler) getNodePodLog(c *gin.Context) (interface{}, error) {
	node, err := h.getAdminNode(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:  c.Request.Context(),
		Resource: node,
		Verb:     v1.CreateVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
		if commonerrors.IsForbidden(err) {
			return nil, commonerrors.NewForbidden("The user is not allowed to get node's log")
		}
		return nil, err
	}

	clusterName := node.GetSpecCluster()
	if clusterName == "" {
		clusterName = v1.GetClusterId(node)
	}
	if clusterName == "" {
		return nil, commonerrors.NewBadRequest("the node is not bound to any cluster")
	}

	labelSelector := labels.SelectorFromSet(map[string]string{
		v1.ClusterManageClusterLabel: clusterName, v1.ClusterManageNodeLabel: node.Name})
	podName, err := h.getLatestPodName(c, labelSelector)
	if err != nil {
		return nil, err
	}
	podLogs, err := h.getPodLog(c, h.clientSet, common.PrimusSafeNamespace, podName, "")
	if err != nil {
		return nil, err
	}
	return &view.GetNodePodLogResponse{
		ClusterId: clusterName,
		NodeId:    node.Name,
		PodId:     podName,
		Logs:      strings.Split(string(podLogs), "\n"),
	}, nil
}

// listNodeRebootLog implements the logic for retrieving node reboot logs.
func (h *Handler) listNodeRebootLog(c *gin.Context) (interface{}, error) {
	node, err := h.getAdminNode(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:  c.Request.Context(),
		Resource: node,
		Verb:     v1.GetVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
		if commonerrors.IsForbidden(err) {
			return nil, commonerrors.NewForbidden("The user is not allowed to get node's log")
		}
		return nil, err
	}

	req := &view.ListNodeRebootLogRequest{}
	if err = c.ShouldBindWith(req, binding.Query); err != nil {
		klog.Errorf("failed to parse query err: %v", err)
		return nil, err
	}
	if req.Limit <= 0 {
		req.Limit = view.DefaultQueryLimit
	}
	if req.Order == "" {
		req.Order = dbclient.DESC
	}

	dbSql, orderBy := cvtToListNodeRebootSql(req, node)
	jobs, err := h.dbClient.SelectJobs(c.Request.Context(), dbSql, orderBy, req.Limit, req.Offset)
	if err != nil {
		return nil, err
	}
	count, err := h.dbClient.CountJobs(c.Request.Context(), dbSql)
	if err != nil {
		return nil, err
	}
	result := &view.ListNodeRebootLogResponse{
		TotalCount: count,
	}
	for _, job := range jobs {
		result.Items = append(result.Items, view.NodeRebootLogResponseItem{
			UserId:       dbutils.ParseNullString(job.UserId),
			UserName:     dbutils.ParseNullString(job.UserName),
			CreationTime: dbutils.ParseNullTimeToString(job.CreationTime),
		})
	}

	return result, nil
}

// getAdminNode retrieves a node resource by name from the k8s cluster.
// Returns an error if the node doesn't exist or the name is empty.
func (h *Handler) getAdminNode(ctx context.Context, name string) (*v1.Node, error) {
	if name == "" {
		return nil, commonerrors.NewBadRequest("the nodeId is empty")
	}
	node := &v1.Node{}
	err := h.Get(ctx, client.ObjectKey{Name: name}, node)
	if err != nil {
		return nil, err
	}
	return node.DeepCopy(), nil
}

type resourceInfo struct {
	resource      corev1.ResourceList
	workloads     []view.WorkloadInfo
	allocatedGPUs int64
}

// getAllUsedResourcePerNode retrieves the amount of resources currently in use on each node.
// Returns a map with the node name as the key, and the value containing the resource usage and associated workload name
func (h *Handler) getAllUsedResourcePerNode(ctx context.Context,
	query *view.ListNodeRequest) (map[string]*resourceInfo, error) {
	result := make(map[string]*resourceInfo)
	var workspaceNames []string
	if query.GetWorkspaceId() != "" {
		workspaceNames = append(workspaceNames, query.GetWorkspaceId())
	}
	workloads, err := h.getRunningWorkloads(ctx, query.GetClusterId(), workspaceNames)
	if err != nil {
		return nil, err
	}

	for _, w := range workloads {
		resourcePerNode, err := commonworkload.GetResourcesPerNode(w, "")
		if err != nil {
			return nil, err
		}
		for nodeName, resList := range resourcePerNode {
			info, ok := result[nodeName]
			if !ok {
				info = &resourceInfo{}
				result[nodeName] = info
			}
			info.resource = quantity.AddResource(info.resource, resList)
			info.workloads = append(info.workloads, generateWorkloadInfo(w))
		}
	}
	return result, nil
}

// getUsedResource retrieves resource usage information for a specific node.
// Calculates the resources currently consumed by workloads on the specified node.
func (h *Handler) getUsedResource(ctx context.Context, node *v1.Node) (*resourceInfo, error) {
	workspace, cluster := v1.GetWorkspaceId(node), v1.GetClusterId(node)
	if cluster == "" && workspace == "" {
		return nil, nil
	}
	// Pods from a previous workspace can still be on the node. Count their GPUs
	// without widening the workspace scope of the existing response fields.
	var workspaces []string
	if cluster == "" {
		workspaces = []string{workspace}
	}
	workloads, err := h.getRunningWorkloads(ctx, cluster, workspaces)
	if err != nil {
		return nil, err
	}
	result := new(resourceInfo)
	for _, w := range workloads {
		// GetResourcesPerNode parses the entire request before filtering by node.
		// Skip unrelated workloads so a malformed request elsewhere cannot affect this node.
		pods := workloadNodePodCount(w, node.Name)
		if pods == 0 {
			continue
		}
		resourcePerNode, err := commonworkload.GetResourcesPerNode(w, node.Name)
		if err != nil {
			return nil, commonerrors.NewInternalError("failed to calculate node resource requests")
		}
		resList, ok := resourcePerNode[node.Name]
		if !ok {
			continue
		}
		for name, amount := range resList {
			if usage.IsGPUResource(string(name)) {
				result.allocatedGPUs += amount.Value()
			}
		}
		if workspace == "" || v1.GetWorkspaceId(w) != workspace || w.Spec.Workspace != workspace {
			continue
		}
		result.resource = quantity.AddResource(result.resource, resList)
		info := generateWorkloadInfo(w)
		info.PodCount = pods
		info.Resources = make(map[string]float64, len(resList))
		for name, amount := range resList {
			if name == corev1.ResourceCPU {
				info.Resources[string(name)] = float64(amount.MilliValue()) / 1000
			} else {
				info.Resources[string(name)] = float64(amount.Value())
			}
		}
		result.workloads = append(result.workloads, info)
	}
	return result, nil
}

func workloadNodePodCount(w *v1.Workload, name string) int {
	count := 0
	if len(w.Status.NodeUsage) != 0 {
		for _, u := range w.Status.NodeUsage {
			if u.Node == name {
				for _, n := range u.Active {
					count += max(0, n)
				}
			}
		}
		return count
	}
	for i := range w.Status.Pods {
		p := &w.Status.Pods[i]
		if p.AdminNodeName == name && v1.IsPodRunning(p) {
			count++
		}
	}
	return count
}

// generateNode creates a new node object based on the creation request.
// Validates the request parameters and create References for the flavors and templates used internally.
func (h *Handler) generateNode(ctx context.Context, requestUser *v1.User, req *view.CreateNodeRequest, body []byte) (*v1.Node, error) {
	node := &v1.Node{}
	if len(req.Labels) > 0 {
		node.Labels = make(map[string]string)
		for key, val := range req.Labels {
			if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
				node.Labels[key] = val
			}
		}
	}

	err := json.Unmarshal(body, &node.Spec)
	if err != nil {
		return nil, err
	}
	if err = validateCreateNodeRequest(req); err != nil {
		return nil, err
	}
	nf, err := h.getAdminNodeFlavor(ctx, req.FlavorId)
	if err != nil {
		return nil, err
	}
	node.Spec.NodeFlavor = commonutils.GenObjectReference(nf.TypeMeta, nf.ObjectMeta)

	if req.TemplateId != "" {
		nt, err := h.getAdminNodeTemplate(ctx, req.TemplateId)
		if err != nil {
			return nil, err
		}
		node.Spec.NodeTemplate = commonutils.GenObjectReference(nt.TypeMeta, nt.ObjectMeta)
	}

	secret, err := h.getAndAuthorizeSecret(ctx, req.SSHSecretId, "", requestUser, v1.GetVerb)
	if err != nil {
		return nil, err
	}
	node.Spec.SSHSecret = commonutils.GenObjectReference(secret.TypeMeta, secret.ObjectMeta)
	v1.SetLabel(node, v1.UserIdLabel, requestUser.Name)
	return node, nil
}

// validateCreateNodeRequest validates CreateNodeRequest and returns an error if validation fails.
func validateCreateNodeRequest(req *view.CreateNodeRequest) error {
	if req.FlavorId == "" {
		return commonerrors.NewBadRequest("the flavorId of request is empty")
	}
	if req.PrivateIP == "" {
		return commonerrors.NewBadRequest("the privateIP of request is empty")
	}
	if req.SSHSecretId == "" {
		return commonerrors.NewBadRequest("the sshSecretId of request is empty")
	}
	return nil
}

// buildNodeLabelSelector constructs a label selector based on query parameters.
// Used to filter nodes by cluster, workspace, or flavor criteria.
func buildNodeLabelSelector(query *view.ListNodeRequest) (labels.Selector, error) {
	var labelSelector = labels.NewSelector()
	if query.ClusterId != nil {
		var req *labels.Requirement
		if *query.ClusterId == "" {
			req, _ = labels.NewRequirement(v1.ClusterIdLabel, selection.DoesNotExist, nil)
		} else {
			req, _ = labels.NewRequirement(v1.ClusterIdLabel, selection.Equals, []string{*query.ClusterId})
		}
		labelSelector = labelSelector.Add(*req)
	}
	if query.WorkspaceId != nil {
		var req *labels.Requirement
		if *query.WorkspaceId == "" {
			req, _ = labels.NewRequirement(v1.WorkspaceIdLabel, selection.DoesNotExist, nil)
		} else {
			req, _ = labels.NewRequirement(v1.WorkspaceIdLabel, selection.Equals, []string{*query.WorkspaceId})
		}
		labelSelector = labelSelector.Add(*req)
	}
	if query.FlavorId != nil {
		var req *labels.Requirement
		req, _ = labels.NewRequirement(v1.NodeFlavorIdLabel, selection.Equals, []string{*query.FlavorId})
		labelSelector = labelSelector.Add(*req)
	}
	return labelSelector, nil
}

// parseListNodeQuery parses and validates the query parameters for node listing.
// Sets default values for pagination and ensures query parameters are valid.
func parseListNodeQuery(c *gin.Context) (*view.ListNodeRequest, error) {
	query := &view.ListNodeRequest{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	if err := validateNodeSortBy(query.SortBy); err != nil {
		return nil, err
	}
	if query.Limit == 0 {
		query.Limit = view.DefaultQueryLimit
	}
	return query, nil
}

// applyNodePatch applies updates to a node based on the patch request.
// Handles label updates, taint modifications, flavor/template changes, and port updates.
func (h *Handler) applyNodePatch(ctx context.Context, node *v1.Node, req *view.PatchNodeRequest, userName string) (bool, error) {
	shouldUpdate := false
	nodesLabelAction := generateNodeLabelAction(node, req)
	if len(nodesLabelAction) > 0 {
		shouldUpdate = true
	}
	if req.Taints != nil {
		for i, t := range *req.Taints {
			key := t.Key
			(*req.Taints)[i].Key = commonfaults.GenerateTaintKey(key)
		}
		if err := h.deleteRelatedFaults(ctx, node, *req.Taints, userName); err != nil {
			return false, err
		}
		if !commonfaults.IsTaintsEqualIgnoreOrder(*req.Taints, node.Spec.Taints) {
			node.Spec.Taints = *req.Taints
			shouldUpdate = true
		}
	}
	if req.FlavorId != nil && *req.FlavorId != "" &&
		(node.Spec.NodeFlavor == nil || *req.FlavorId != node.Spec.NodeFlavor.Name) {
		nf, err := h.getAdminNodeFlavor(ctx, *req.FlavorId)
		if err != nil {
			return false, err
		}
		node.Spec.NodeFlavor = commonutils.GenObjectReference(nf.TypeMeta, nf.ObjectMeta)
		nodesLabelAction[v1.NodeFlavorIdLabel] = v1.NodeActionAdd
		shouldUpdate = true
	}
	if req.TemplateId != nil && *req.TemplateId != "" &&
		(node.Spec.NodeTemplate == nil || *req.TemplateId != node.Spec.NodeTemplate.Name) {
		nt, err := h.getAdminNodeTemplate(ctx, *req.TemplateId)
		if err != nil {
			return false, err
		}
		node.Spec.NodeTemplate = commonutils.GenObjectReference(nt.TypeMeta, nt.ObjectMeta)
		shouldUpdate = true
	}
	if req.Port != nil && *req.Port > 0 && *req.Port != node.GetSpecPort() {
		node.Spec.Port = pointer.Int32(*req.Port)
		shouldUpdate = true
	}
	if req.PrivateIP != nil && *req.PrivateIP != node.Spec.PrivateIP {
		node.Spec.PrivateIP = *req.PrivateIP
		shouldUpdate = true
	}
	if len(nodesLabelAction) > 0 {
		v1.SetAnnotation(node, v1.NodeLabelAction, string(jsonutils.MarshalSilently(nodesLabelAction)))
	}
	return shouldUpdate, nil
}

// deleteRelatedFaults removes fault resources associated with removed taints.
// Ensures that faults corresponding to removed taints are cleaned up. A fault from alerts that have not resolved is
// stopped by the user, as from the faults page: deleted, it would be made again.
func (h *Handler) deleteRelatedFaults(ctx context.Context, node *v1.Node, newTaints []corev1.Taint, userName string) error {
	if node.GetSpecCluster() == "" {
		return nil
	}
	newTaintKeys := sets.NewSet()
	for _, t := range newTaints {
		newTaintKeys.Insert(t.Key)
	}
	for _, t := range node.Spec.Taints {
		if newTaintKeys.Has(t.Key) {
			continue
		}
		id := v1.GetIdByTaintKey(t.Key)
		faultId := commonfaults.GenerateFaultId(node.Name, id)
		fault, err := h.getAdminFault(ctx, faultId)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if fault.GetDeletionTimestamp().IsZero() {
			if err = h.endFault(ctx, fault, userName); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleteNodes implements batch node deleting logic.
// Processes multiple nodes deleting concurrently with error handling.
func (h *Handler) deleteNodes(c *gin.Context) (interface{}, error) {
	return h.handleBatchNodes(c, BatchDelete)
}

// handleBatchNodes processes batch operations on multiple nodes.
// Supports delete actions with concurrent execution.
func (h *Handler) handleBatchNodes(c *gin.Context, action WorkloadBatchAction) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)

	req := &view.BatchNodesRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		return nil, err
	}
	count := len(req.NodeIds)
	if count == 0 {
		return nil, commonerrors.NewBadRequest("nodeIds cannot be empty")
	}
	ch := make(chan string, count)
	defer close(ch)
	for _, id := range req.NodeIds {
		ch <- id
	}

	success, err := concurrent.Exec(count, func() error {
		nodeId := <-ch
		var innerErr error
		switch action {
		case BatchDelete:
			_, innerErr = h.deleteNodeImpl(c, nodeId, requestUser, roles, req.Force)
		default:
			return commonerrors.NewInternalError("invalid action")
		}
		return innerErr
	})
	if success == 0 {
		return nil, commonerrors.NewInternalError(err.Error())
	}
	return nil, nil
}

// generateNodeLabelAction determines label changes needed for a node update.
// Compares current and requested labels to generate add/remove actions.
func generateNodeLabelAction(node *v1.Node, req *view.PatchNodeRequest) map[string]string {
	nodesLabelAction := make(map[string]string)
	if req.Labels != nil {
		customerLabels := getNodeCustomerLabels(node.Labels)
		for key, val := range customerLabels {
			val2, ok := (*req.Labels)[key]
			if !ok {
				nodesLabelAction[key] = v1.NodeActionRemove
				v1.RemoveLabel(node, key)
			} else if val != val2 {
				nodesLabelAction[key] = v1.NodeActionAdd
				v1.SetLabel(node, key, val2)
			}
		}
		for key, val := range *req.Labels {
			if _, ok := customerLabels[key]; !ok {
				nodesLabelAction[key] = v1.NodeActionAdd
				v1.SetLabel(node, key, val)
			}
		}
	}
	return nodesLabelAction
}

// nodeContributesAvailable reports whether a node exposes available resources.
// It mirrors the inclusion rule of the workspace available quota
// (getWorkspaceAvailQuota): an unavailable (abnormal) node, or a node whose
// flavor no longer matches its workspace flavor, contributes no schedulable
// capacity and therefore reports zero available, so the per-node view sums up
// to the workspace available quota. workspaceFlavor is the node's workspace
// NodeFlavor; it is empty when the node has no workspace or the flavor is
// unknown, in which case only node availability is considered.
func nodeContributesAvailable(node *v1.Node, workspaceFlavor string) bool {
	if !node.IsAvailable(false) {
		return false
	}
	if workspaceFlavor == "" {
		return true
	}
	return v1.GetNodeFlavorId(node) == workspaceFlavor
}

// cvtToNodeResponseItem converts a node object to a response item format.
// Includes resource availability, phase information, and workload details.
func cvtToNodeResponseItem(node *v1.Node, usedResource *resourceInfo, contributesAvail bool) view.NodeResponseItem {
	result := view.NodeResponseItem{
		NodeBriefResponseItem: convertToNodeBriefResponse(node),
		ClusterId:             v1.GetClusterId(node),
		Phase:                 string(node.GetPhase()),
		TotalResources:        cvtToResourceList(node.Status.Resources),
		CreationTime:          timeutil.FormatRFC3339(node.CreationTimestamp.Time),
		IsControlPlane:        v1.IsControlPlane(node),
		IsAddonsInstalled:     v1.IsNodeTemplateInstalled(node),
	}
	result.Workspace.Id = v1.GetWorkspaceId(node)
	// Available resources are the node allocatable with the system reserve
	// removed (GetAvailableResource) minus the resources in use on the node,
	// clamped to a minimum of zero so an over-committed node reports 0 rather
	// than a negative value. A node that contributes no schedulable capacity to
	// its workspace -- an abnormal node, or one whose flavor no longer matches
	// its workspace -- reports zero available, keeping the per-node view
	// consistent with the workspace available quota (getWorkspaceAvailQuota).
	availResource := quantity.GetAvailableResource(node.Status.Resources)
	if usedResource != nil && len(usedResource.resource) > 0 {
		availResource = quantity.SubResource(availResource, usedResource.resource)
		result.Workloads = usedResource.workloads
	}
	if !contributesAvail {
		availResource = quantity.MultiResource(node.Status.Resources, 0)
	}
	result.AvailResources = cvtToResourceList(quantity.NonNegative(availResource))
	return result
}

// cvtToGetNodeResponse converts a node object to a detailed response format.
// Includes all node details, taints, labels, and template information.
func cvtToGetNodeResponse(n *v1.Node, usedResource *resourceInfo, contributesAvail bool) view.GetNodeResponse {
	result := view.GetNodeResponse{
		NodeResponseItem: cvtToNodeResponseItem(n, usedResource, contributesAvail),
	}
	if usedResource != nil {
		result.GPUCounts.Allocated = pointer.Int64(usedResource.allocatedGPUs)
	}
	result.FlavorId = v1.GetNodeFlavorId(n)
	result.Taints = getPrimusTaints(n.Status.Taints)
	result.Labels = getNodeCustomerLabels(n.Labels)
	if n.Spec.NodeTemplate != nil {
		result.TemplateId = n.Spec.NodeTemplate.Name
	}
	lastStartupTime := timeutil.CvtStrUnixToTime(v1.GetNodeStartupTime(n))
	result.LastStartupTime = timeutil.FormatRFC3339(lastStartupTime)
	return result
}

// convertToNodeBriefResponse converts a node object to a brief response format.
// Returns basic node information including ID, name, internal IP, availability status, and message.
func convertToNodeBriefResponse(node *v1.Node) view.NodeBriefResponseItem {
	isAvailable, message := node.CheckAvailable(false)
	internalIP := node.Spec.PrivateIP
	if internalIP == "" {
		internalIP = node.Status.MachineStatus.PrivateIP
	}
	return view.NodeBriefResponseItem{
		NodeId:     node.Name,
		NodeName:   v1.GetDisplayName(node),
		InternalIP: internalIP,
		Available:  isAvailable,
		Message:    message,
	}
}

// getNodeCustomerLabels extracts customer-defined labels from a node's label set.
// Filters out system labels to return only user-defined labels.
func getNodeCustomerLabels(labels map[string]string) map[string]string {
	result := make(map[string]string)
	for key, val := range labels {
		if strings.HasPrefix(key, v1.PrimusSafePrefix) || key == v1.KubernetesControlPlane {
			continue
		}
		result[key] = val
	}
	return result
}

// getPrimusTaints extracts Primus-specific taints from a list of taints.
// Removes the Primus prefix and returns only the relevant taints.
func getPrimusTaints(taints []corev1.Taint) []corev1.Taint {
	var result []corev1.Taint
	for i, t := range taints {
		if strings.HasPrefix(t.Key, v1.PrimusSafePrefix) {
			taints[i].Key = taints[i].Key[len(v1.PrimusSafePrefix):]
			result = append(result, taints[i])
		}
	}
	return result
}

// cvtToListNodeRebootSql converts the reboot log query parameters into SQL conditions and order by clauses.
// It filters jobs that are not deleted, related to the given node, and of reboot type.
// Time range filters and sorting options are applied if specified in the query.
func cvtToListNodeRebootSql(query *view.ListNodeRebootLogRequest, node *v1.Node) (sqrl.Sqlizer, []string) {
	dbTags := dbclient.GetOpsJobFieldTags()
	creationTime := dbclient.GetFieldTag(dbTags, "CreationTime")
	dbSql := sqrl.And{
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "IsDeleted"): false},
		sqrl.Expr("outputs::jsonb @> ?", fmt.Sprintf(`[{"value": "%s"}]`, node.Name)),
		sqrl.Eq{dbclient.GetFieldTag(dbTags, "type"): v1.OpsJobRebootType},
	}
	if !query.SinceTime.IsZero() {
		dbSql = append(dbSql, sqrl.GtOrEq{creationTime: query.SinceTime})
	}
	if !query.UntilTime.IsZero() {
		dbSql = append(dbSql, sqrl.LtOrEq{creationTime: query.UntilTime})
	}
	orderBy := buildOrderBy(query.SortBy, query.Order, dbTags)
	return dbSql, orderBy
}

// generateWorkloadInfo creates a WorkloadInfo struct from a workload object.
func generateWorkloadInfo(workload *v1.Workload) view.WorkloadInfo {
	return view.WorkloadInfo{
		Id:          workload.Name,
		Kind:        workload.Spec.Kind,
		UserId:      v1.GetUserName(workload),
		WorkspaceId: workload.Spec.Workspace,
		OwnerId:     v1.GetUserId(workload),
	}
}

// getNodeGpuUtilization retrieves GPU utilization for nodes from node_statistic table
// Returns a map with node name as key and GPU utilization as value
func (h *Handler) getNodeGpuUtilization(ctx context.Context, clusterId string, nodes []*v1.Node) (map[string]float64, error) {
	if len(nodes) == 0 {
		return make(map[string]float64), nil
	}

	// If dbClient is not initialized, return empty map
	// This can happen in test scenarios or when database is not configured
	if h.dbClient == nil {
		klog.V(4).Info("dbClient is nil, returning empty GPU utilization map")
		return make(map[string]float64), nil
	}

	// Build node names list
	nodeNames := make([]string, 0, len(nodes))
	for _, node := range nodes {
		nodeNames = append(nodeNames, node.Name)
	}

	klog.V(4).Infof("Querying GPU utilization from DB - cluster: %q, nodes: %v", clusterId, nodeNames)
	// Use database client to query node_statistic table
	result, err := h.dbClient.GetNodeGpuUtilizationMap(ctx, clusterId, nodeNames)
	if err != nil {
		return nil, err
	}
	klog.V(4).Infof("DB query returned %d entries: %v", len(result), result)
	return result, nil
}

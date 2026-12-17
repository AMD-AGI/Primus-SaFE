/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"reflect"
	"sort"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// CreateStorageCluster handles the creation of a storage cluster resource.
// A storage cluster either takes over the nodes of an existing Ceph cluster or installs a new one.
func (h *Handler) CreateStorageCluster(c *gin.Context) {
	handle(c, h.createStorageCluster)
}

// ListStorageCluster handles listing storage clusters, optionally of one hosting cluster.
func (h *Handler) ListStorageCluster(c *gin.Context) {
	handle(c, h.listStorageCluster)
}

// GetStorageCluster retrieves detailed information about a specific storage cluster.
func (h *Handler) GetStorageCluster(c *gin.Context) {
	handle(c, h.getStorageCluster)
}

// PatchStorageCluster handles changes to the nodes, the data disk counts and the erasing of removed
// data disks of a storage cluster.
func (h *Handler) PatchStorageCluster(c *gin.Context) {
	handle(c, h.patchStorageCluster)
}

// DeleteStorageCluster handles deletion of a storage cluster resource.
// The deletionPolicy query parameter chooses whether the backing storage is kept or destroyed.
func (h *Handler) DeleteStorageCluster(c *gin.Context) {
	handle(c, h.deleteStorageCluster)
}

// ListStorageNode handles listing the nodes of a cluster with the data disks they can give to storage.
func (h *Handler) ListStorageNode(c *gin.Context) {
	handle(c, h.listStorageNode)
}

// createStorageCluster implements the storage cluster creation logic.
func (h *Handler) createStorageCluster(c *gin.Context) (interface{}, error) {
	if err := h.authorizeKind(c, v1.StorageClusterKind, "", v1.CreateVerb); err != nil {
		return nil, err
	}
	req := &view.CreateStorageClusterRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Name == "" {
		return nil, commonerrors.NewBadRequest("the name is empty")
	}
	sc := &v1.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: req.Name,
			Labels: map[string]string{
				v1.DisplayNameLabel: req.Name,
				v1.UserIdLabel:      c.GetString(common.UserId),
			},
		},
		Spec: v1.StorageClusterSpec{
			Cluster: req.ClusterId,
			Type:    req.Type,
			Ceph:    req.Ceph,
			Nodes:   req.Nodes,
		},
	}
	if err = h.Create(c.Request.Context(), sc); err != nil {
		klog.ErrorS(err, "failed to create storage cluster")
		return nil, err
	}
	klog.InfoS("created storage cluster", "name", sc.Name, "cluster", sc.Spec.Cluster)
	return &view.CreateStorageClusterResponse{StorageClusterId: sc.Name}, nil
}

// listStorageCluster implements the storage cluster listing logic.
// The clusterId query parameter limits the result to one hosting cluster.
func (h *Handler) listStorageCluster(c *gin.Context) (interface{}, error) {
	if err := h.authorizeKind(c, v1.StorageClusterKind, "", v1.ListVerb); err != nil {
		return nil, err
	}
	var opts []client.ListOption
	if clusterId := c.Query("clusterId"); clusterId != "" {
		opts = append(opts, client.MatchingLabels{v1.ClusterIdLabel: clusterId})
	}
	list := &v1.StorageClusterList{}
	if err := h.List(c.Request.Context(), list, opts...); err != nil {
		klog.ErrorS(err, "failed to list storage clusters")
		return nil, err
	}
	result := view.ListStorageClusterResponse{Items: []view.StorageClusterResponseItem{}}
	for i := range list.Items {
		result.Items = append(result.Items, cvtToStorageClusterResponseItem(&list.Items[i]))
	}
	sort.Slice(result.Items, func(i, j int) bool {
		return result.Items[i].StorageClusterId < result.Items[j].StorageClusterId
	})
	result.TotalCount = len(result.Items)
	return result, nil
}

// getStorageCluster implements the logic for retrieving a single storage cluster.
func (h *Handler) getStorageCluster(c *gin.Context) (interface{}, error) {
	name := c.GetString(common.Name)
	if err := h.authorizeKind(c, v1.StorageClusterKind, name, v1.GetVerb); err != nil {
		return nil, err
	}
	sc, err := h.getAdminStorageCluster(c.Request.Context(), name)
	if err != nil {
		return nil, err
	}
	return cvtToStorageClusterResponseItem(sc), nil
}

// patchStorageCluster replaces the node list of a storage cluster and sets whether removed data disks
// are erased and whether data disks are added on tainted nodes.
func (h *Handler) patchStorageCluster(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	if err := h.authorizeKind(c, v1.StorageClusterKind, name, v1.UpdateVerb); err != nil {
		return nil, err
	}
	sc, err := h.getAdminStorageCluster(ctx, name)
	if err != nil {
		return nil, err
	}
	if !sc.GetDeletionTimestamp().IsZero() {
		return nil, commonerrors.NewBadRequest("the storage cluster is being deleted")
	}
	req := &view.PatchStorageClusterRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	original := client.MergeFrom(sc.DeepCopy())
	changed := false
	if req.Nodes != nil && !reflect.DeepEqual(*req.Nodes, sc.Spec.Nodes) {
		sc.Spec.Nodes = *req.Nodes
		changed = true
	}
	if req.WipeRemovedDisks != nil && *req.WipeRemovedDisks != sc.Spec.WipeRemovedDisks {
		sc.Spec.WipeRemovedDisks = *req.WipeRemovedDisks
		changed = true
	}
	if req.TolerateNodeTaints != nil && *req.TolerateNodeTaints != sc.Spec.TolerateNodeTaints {
		sc.Spec.TolerateNodeTaints = *req.TolerateNodeTaints
		changed = true
	}
	if !changed {
		return nil, nil
	}
	if err = h.Patch(ctx, sc, original); err != nil {
		klog.ErrorS(err, "failed to patch storage cluster", "name", sc.Name)
		return nil, err
	}
	klog.InfoS("patched storage cluster", "name", sc.Name, "nodes", sc.Spec.Nodes,
		"wipeRemovedDisks", sc.Spec.WipeRemovedDisks, "tolerateNodeTaints", sc.Spec.TolerateNodeTaints)
	return nil, nil
}

// deleteStorageCluster implements storage cluster deletion logic.
// The deletionPolicy query parameter replaces the deletion policy of the storage cluster first; it
// cannot differ from the current policy once the deletion has started.
func (h *Handler) deleteStorageCluster(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	if err := h.authorizeKind(c, v1.StorageClusterKind, name, v1.DeleteVerb); err != nil {
		return nil, err
	}
	sc, err := h.getAdminStorageCluster(ctx, name)
	if err != nil {
		return nil, err
	}
	policy := v1.StorageDeletionPolicy(c.Query("deletionPolicy"))
	switch policy {
	case "", sc.Spec.DeletionPolicy:
	case v1.StorageDeletionRetain, v1.StorageDeletionDestroy:
		if !sc.GetDeletionTimestamp().IsZero() {
			return nil, commonerrors.NewBadRequest("the deletion policy cannot be changed once the deletion has started")
		}
		original := client.MergeFrom(sc.DeepCopy())
		sc.Spec.DeletionPolicy = policy
		if err = h.Patch(ctx, sc, original); err != nil {
			klog.ErrorS(err, "failed to set the deletion policy of storage cluster", "name", sc.Name)
			return nil, err
		}
	default:
		return nil, commonerrors.NewBadRequest("the deletionPolicy must be Retain or Destroy")
	}
	if err = h.Delete(ctx, sc); err != nil {
		klog.ErrorS(err, "failed to delete storage cluster", "name", sc.Name)
		return nil, err
	}
	klog.Infof("deleted storage cluster %s with deletion policy %s", sc.Name, sc.Spec.DeletionPolicy)
	return nil, nil
}

// listStorageNode lists the nodes of a cluster with the data disks of their node flavor and the number
// of data disks each already gives to a storage cluster.
func (h *Handler) listStorageNode(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	if err := h.authorizeKind(c, v1.StorageClusterKind, "", v1.ListVerb); err != nil {
		return nil, err
	}
	cluster, err := h.getAdminCluster(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	nodes, err := commonnodes.GetNodesOfCluster(ctx, h.Client, cluster.Name, commonnodes.FilterDeletingNode)
	if err != nil {
		return nil, err
	}
	flavors := &v1.NodeFlavorList{}
	if err = h.List(ctx, flavors); err != nil {
		return nil, err
	}
	dataDisks := map[string]*v1.DiskFlavor{}
	for i := range flavors.Items {
		dataDisks[flavors.Items[i].Name] = flavors.Items[i].Spec.DataDisk
	}
	storages := &v1.StorageClusterList{}
	if err = h.List(ctx, storages, client.MatchingLabels{v1.ClusterIdLabel: cluster.Name}); err != nil {
		return nil, err
	}
	used := map[string]view.StorageNodeResponseItem{}
	for i := range storages.Items {
		for _, n := range storages.Items[i].Status.Nodes {
			used[n.Name] = view.StorageNodeResponseItem{
				UsedDiskCount:    len(n.Devices),
				StorageClusterId: storages.Items[i].Name,
			}
		}
	}

	result := view.ListStorageNodeResponse{Items: []view.StorageNodeResponseItem{}}
	for i := range nodes {
		item := used[nodes[i].Name]
		item.NodeId = nodes[i].Name
		item.FlavorId = v1.GetNodeFlavorId(&nodes[i])
		if dataDisk := dataDisks[item.FlavorId]; dataDisk != nil {
			item.DataDiskCount = dataDisk.Count
			item.DataDiskBytes = dataDisk.Quantity.Value()
			item.DataDiskType = dataDisk.Type
		}
		result.Items = append(result.Items, item)
	}
	sort.Slice(result.Items, func(i, j int) bool { return result.Items[i].NodeId < result.Items[j].NodeId })
	result.TotalCount = len(result.Items)
	return result, nil
}

// getAdminStorageCluster retrieves a storage cluster resource by ID.
func (h *Handler) getAdminStorageCluster(ctx context.Context, name string) (*v1.StorageCluster, error) {
	if name == "" {
		return nil, commonerrors.NewBadRequest("the storageClusterId is empty")
	}
	sc := &v1.StorageCluster{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, sc); err != nil {
		klog.ErrorS(err, "failed to get storage cluster")
		return nil, err
	}
	return sc.DeepCopy(), nil
}

// cvtToStorageClusterResponseItem converts a storage cluster object to a response item format.
func cvtToStorageClusterResponseItem(sc *v1.StorageCluster) view.StorageClusterResponseItem {
	item := view.StorageClusterResponseItem{
		StorageClusterId:   sc.Name,
		ClusterId:          sc.Spec.Cluster,
		Type:               sc.Spec.Type,
		DeletionPolicy:     sc.Spec.DeletionPolicy,
		Ceph:               sc.Spec.Ceph,
		Nodes:              sc.Spec.Nodes,
		WipeRemovedDisks:   sc.Spec.WipeRemovedDisks,
		TolerateNodeTaints: sc.Spec.TolerateNodeTaints,
		Phase:              sc.Status.Phase,
		Message:            sc.Status.Message,
		Health:             sc.Status.Health,
		Capacity:           sc.Status.Capacity,
		NodeStatus:         sc.Status.Nodes,
		Removals:           sc.Status.Removals,
		TaintedNodes:       sc.Status.TaintedNodes,
		CreationTime:       timeutil.FormatRFC3339(sc.CreationTimestamp.Time),
	}
	if item.Nodes == nil {
		item.Nodes = []v1.StorageNode{}
	}
	if item.NodeStatus == nil {
		item.NodeStatus = []v1.StorageNodeStatus{}
	}
	if item.Removals == nil {
		item.Removals = []v1.StorageDiskRemoval{}
	}
	if item.TaintedNodes == nil {
		item.TaintedNodes = []v1.StorageTaintedNode{}
	}
	if !sc.GetDeletionTimestamp().IsZero() {
		item.Phase = v1.StorageClusterDeleting
	}
	if sc.Status.UpdateTime != nil {
		item.UpdateTime = timeutil.FormatRFC3339(sc.Status.UpdateTime.Time)
	}
	return item
}

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

type CreateStorageClusterRequest struct {
	// Used to generate the storage cluster ID, which will do normalization processing, e.g. lowercase
	Name string `json:"name"`
	// The cluster that hosts the storage
	ClusterId string `json:"clusterId"`
	// Storage backend type, e.g. ceph
	Type v1.StorageClusterType `json:"type"`
	// Location of the Ceph cluster on the hosting cluster. With provision set, a new Ceph is installed
	// on the nodes; without it an existing Ceph is taken over
	Ceph *v1.CephStorageSpec `json:"ceph,omitempty"`
	// Nodes that contribute data disks
	Nodes []v1.StorageNode `json:"nodes,omitempty"`
}

type CreateStorageClusterResponse struct {
	// Storage cluster ID
	StorageClusterId string `json:"storageClusterId"`
}

type ListStorageClusterResponse struct {
	// The total number of storage clusters
	TotalCount int                          `json:"totalCount"`
	Items      []StorageClusterResponseItem `json:"items"`
}

type StorageClusterResponseItem struct {
	// Storage cluster ID
	StorageClusterId string `json:"storageClusterId"`
	// The cluster that hosts the storage
	ClusterId string `json:"clusterId"`
	// Storage backend type
	Type v1.StorageClusterType `json:"type"`
	// What happens to the backing storage when the storage cluster is deleted
	DeletionPolicy v1.StorageDeletionPolicy `json:"deletionPolicy"`
	// Location of the Ceph cluster on the hosting cluster
	Ceph *v1.CephStorageSpec `json:"ceph,omitempty"`
	// Requested data disks of each node
	Nodes []v1.StorageNode `json:"nodes"`
	// Whether a data disk is erased after it has left the storage
	WipeRemovedDisks bool `json:"wipeRemovedDisks"`
	// Whether data disks are added on nodes carrying taints the storage daemons do not tolerate
	TolerateNodeTaints bool `json:"tolerateNodeTaints"`
	// Storage cluster phase
	Phase v1.StorageClusterPhase `json:"phase"`
	// Description of the current phase
	Message string `json:"message"`
	// Health reported by the backend
	Health string `json:"health"`
	// Raw capacity reported by the backend
	Capacity v1.Capacity `json:"capacity"`
	// Observed devices and storage daemons of each node
	NodeStatus []v1.StorageNodeStatus `json:"nodeStatus"`
	// Data disks leaving the storage, handled one at a time in the listed order
	Removals []v1.StorageDiskRemoval `json:"removals"`
	// Nodes providing data disks that carry taints the storage daemons do not tolerate
	TaintedNodes []v1.StorageTaintedNode `json:"taintedNodes"`
	// Creation time (RFC3339)
	CreationTime string `json:"creationTime"`
	// Last status update time (RFC3339)
	UpdateTime string `json:"updateTime"`
}

type PatchStorageClusterRequest struct {
	// The complete list of nodes and the number of data disks each gives to the storage
	Nodes *[]v1.StorageNode `json:"nodes,omitempty"`
	// Whether a data disk is erased after it has left the storage. A disk that is not erased is not
	// picked as a blank disk later
	WipeRemovedDisks *bool `json:"wipeRemovedDisks,omitempty"`
	// Whether data disks are added on nodes carrying taints the storage daemons do not tolerate; the
	// storage daemons are then set to tolerate every taint. It cannot be turned off again
	TolerateNodeTaints *bool `json:"tolerateNodeTaints,omitempty"`
}

type ListStorageNodeResponse struct {
	// The total number of nodes
	TotalCount int                       `json:"totalCount"`
	Items      []StorageNodeResponseItem `json:"items"`
}

type StorageNodeResponseItem struct {
	// Node ID
	NodeId string `json:"nodeId"`
	// Node flavor ID
	FlavorId string `json:"flavorId"`
	// Number of data disks of the node flavor
	DataDiskCount int `json:"dataDiskCount"`
	// Size of one data disk of the node flavor, in bytes
	DataDiskBytes int64 `json:"dataDiskBytes"`
	// Type of the data disks of the node flavor
	DataDiskType v1.StorageType `json:"dataDiskType"`
	// Number of data disks the node already gives to a storage cluster
	UsedDiskCount int `json:"usedDiskCount"`
	// The storage cluster that uses data disks of the node
	StorageClusterId string `json:"storageClusterId"`
}

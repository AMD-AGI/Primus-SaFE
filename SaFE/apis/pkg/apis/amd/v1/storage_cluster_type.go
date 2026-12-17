/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type (
	StorageType           string
	StorageClusterType    string
	StorageClusterPhase   string
	StorageDeletionPolicy string
	StorageRemovalPhase   string
)

const (
	StorageClusterKind = "StorageCluster"

	NVME StorageType = "nvme"
	SSD  StorageType = "ssd"
	HDD  StorageType = "hdd"

	// StorageClusterCeph is a Ceph cluster run by the Rook operator.
	StorageClusterCeph StorageClusterType = "ceph"

	// StorageClusterPending means the backing storage has not been found on the cluster yet.
	StorageClusterPending StorageClusterPhase = "Pending"
	// StorageClusterReady means every requested data disk is serving.
	StorageClusterReady StorageClusterPhase = "Ready"
	// StorageClusterCreating means the backing storage is being installed.
	StorageClusterCreating StorageClusterPhase = "Creating"
	// StorageClusterScaling means data disks are being added or removed.
	StorageClusterScaling StorageClusterPhase = "Scaling"
	// StorageClusterDeleting means the backing storage is being destroyed.
	StorageClusterDeleting StorageClusterPhase = "Deleting"
	// StorageClusterFailed means the last operation could not be carried out.
	StorageClusterFailed StorageClusterPhase = "Failed"

	// StorageDeletionRetain keeps the backing storage when the StorageCluster is deleted.
	StorageDeletionRetain StorageDeletionPolicy = "Retain"
	// StorageDeletionDestroy removes the backing storage and its data when the StorageCluster is deleted.
	StorageDeletionDestroy StorageDeletionPolicy = "Destroy"

	// StorageRemovalPending means the removal of the data disk has not started and can still be withdrawn.
	StorageRemovalPending StorageRemovalPhase = "Pending"
	// StorageRemovalDraining means the data of the disk is moving to the other disks.
	StorageRemovalDraining StorageRemovalPhase = "Draining"
	// StorageRemovalPurging means the storage daemon of the disk is being removed from the storage.
	StorageRemovalPurging StorageRemovalPhase = "Purging"
	// StorageRemovalWiping means the content of the disk is being erased.
	StorageRemovalWiping StorageRemovalPhase = "Wiping"

	// DefaultCephNamespace is the namespace of the Rook CephCluster when none is given.
	DefaultCephNamespace = "rook-ceph"
	// DefaultCephName is the name of the Rook CephCluster when none is given.
	DefaultCephName = "rook-ceph"
)

type Capacity struct {
	TotalBytes     uint64 `json:"bytesTotal,omitempty"`
	UsedBytes      uint64 `json:"bytesUsed,omitempty"`
	AvailableBytes uint64 `json:"bytesAvailable,omitempty"`
	LastUpdated    string `json:"lastUpdated,omitempty"`
}

// CephProvisionSpec describes a Ceph cluster installed by the StorageCluster.
type CephProvisionSpec struct {
	// Number of copies the default pools keep of the data, each on a different node.
	// Defaults to the number of nodes, at most 3.
	ReplicaSize int `json:"replicaSize,omitempty"`
	// Whether an object store is created besides the block pool and the filesystem. Defaults to true.
	ObjectStore *bool `json:"objectStore,omitempty"`
}

// CephStorageSpec locates the Rook CephCluster that backs a StorageCluster.
type CephStorageSpec struct {
	// Namespace of the CephCluster on the hosting cluster
	Namespace string `json:"namespace,omitempty"`
	// Name of the CephCluster on the hosting cluster
	Name string `json:"name,omitempty"`
	// When set, the Rook operator, the CephCluster, its default pools and storage classes are installed on
	// the nodes of the spec. When unset, the CephCluster already exists and is taken over.
	Provision *CephProvisionSpec `json:"provision,omitempty"`
}

// StorageNode is a node that contributes data disks to the storage.
type StorageNode struct {
	// Name of the SaFE node
	Name string `json:"name"`
	// Number of data disks of the node given to the storage, at most the dataDisk count of its node flavor.
	// Lowering it removes the data disks listed last for the node; 0 removes the node from the storage.
	DiskCount int `json:"diskCount"`
}

// StorageClusterSpec defines the desired state of StorageCluster
type StorageClusterSpec struct {
	// The SaFE cluster that hosts the storage
	Cluster string `json:"cluster"`
	// Storage backend type
	Type StorageClusterType `json:"type"`
	// What happens to the backing storage when the StorageCluster is deleted
	DeletionPolicy StorageDeletionPolicy `json:"deletionPolicy,omitempty"`
	// Ceph backend settings, used when type is ceph
	Ceph *CephStorageSpec `json:"ceph,omitempty"`
	// Nodes that contribute data disks. The storage keeps exactly the listed number of data disks on each
	// of them; nodes of the backing storage that are not listed are added to the list.
	Nodes []StorageNode `json:"nodes,omitempty"`
	// Whether a data disk removed from the storage is erased. A disk that is not erased keeps the data of
	// its storage daemon and is not selected as a blank data disk again.
	WipeRemovedDisks bool `json:"wipeRemovedDisks,omitempty"`
	// Whether the data disks asked of tainted nodes are added. It is set anew with every change of the
	// nodes. When true, the storage daemons are set to tolerate every taint once a tainted node gives
	// data disks; when false, the data disks of tainted nodes are not added.
	TolerateNodeTaints bool `json:"tolerateNodeTaints,omitempty"`
}

// StorageOsd is a storage daemon serving one data disk.
type StorageOsd struct {
	// Daemon id
	Id string `json:"id"`
	// Whether the daemon is running
	Ready bool `json:"ready"`
}

// StorageNodeStatus is the observed state of a node of the storage.
type StorageNodeStatus struct {
	// Name of the SaFE node
	Name string `json:"name"`
	// Node flavor of the node
	Flavor string `json:"flavor,omitempty"`
	// Device paths of the data disks given to the storage
	Devices []string `json:"devices,omitempty"`
	// Storage daemons running on the node
	Osds []StorageOsd `json:"osds,omitempty"`
}

// StorageDiskRemoval is a data disk that is leaving the storage.
type StorageDiskRemoval struct {
	// Name of the SaFE node
	Node string `json:"node"`
	// Device path of the data disk
	Device string `json:"device"`
	// Id of the storage daemon serving the disk, empty when the disk has none
	OsdId string `json:"osdId,omitempty"`
	// Whether the disk is erased once its storage daemon is removed
	Wipe  bool                `json:"wipe,omitempty"`
	Phase StorageRemovalPhase `json:"phase"`
	// Reason the removal is waiting or was refused
	Message string `json:"message,omitempty"`
}

// StorageDiskAddition is a node whose added data disks are being brought into use.
type StorageDiskAddition struct {
	// Name of the SaFE node
	Node string `json:"node"`
	// Ids of the storage daemons of the node whose weight is left as it is: the daemons the node had
	// before the data disks were added and the daemons that have been given their weight since
	Osds []string `json:"osds,omitempty"`
	// Reason the storage daemons of the added data disks have not been given their weight
	Message string `json:"message,omitempty"`
}

// StorageTaintedNode is a node carrying taints that no toleration of the storage daemons names.
type StorageTaintedNode struct {
	// Name of the SaFE node
	Node string `json:"node"`
	// The taints of the node that no toleration of the storage daemons names, each as key:effect
	Taints []string `json:"taints,omitempty"`
}

// StorageClusterStatus defines the observed state of StorageCluster
type StorageClusterStatus struct {
	Phase StorageClusterPhase `json:"phase,omitempty"`
	// Description of the current phase
	Message string `json:"message,omitempty"`
	// Health reported by the backend, e.g. HEALTH_OK
	Health string `json:"health,omitempty"`
	// Raw capacity reported by the backend
	Capacity Capacity `json:"capacity,omitempty"`
	// Observed state of each node
	Nodes []StorageNodeStatus `json:"nodes,omitempty"`
	// Nodes whose added data disks wait for their storage daemons to be given a weight
	Additions []StorageDiskAddition `json:"additions,omitempty"`
	// Data disks leaving the storage, handled one at a time in the listed order
	Removals []StorageDiskRemoval `json:"removals,omitempty"`
	// Nodes providing data disks that carry taints no toleration of the storage daemons names
	TaintedNodes []StorageTaintedNode `json:"taintedNodes,omitempty"`
	// Whether the nodes of an existing backend have been imported into the spec
	Imported bool `json:"imported,omitempty"`
	// Whether the pools and storage classes of a storage installed by the StorageCluster have been set up
	Provisioned bool         `json:"provisioned,omitempty"`
	UpdateTime  *metav1.Time `json:"updateTime,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.cluster`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Health",type=string,JSONPath=`.status.health`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:webhook:path=/mutate-amd-primus-safe-v1-storagecluster,mutating=true,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=storageclusters,verbs=create;update,versions=v1,name=mstoragecluster.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:webhook:path=/validate-amd-primus-safe-v1-storagecluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=amd.com,resources=storageclusters,verbs=create;update,versions=v1,name=vstoragecluster.kb.io,admissionReviewVersions={v1,v1beta1}
// +kubebuilder:rbac:groups=amd.com,resources=storageclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=amd.com,resources=storageclusters/status,verbs=get;update;patch

type StorageCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StorageClusterSpec   `json:"spec,omitempty"`
	Status StorageClusterStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
type StorageClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StorageCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StorageCluster{}, &StorageClusterList{})
}

// CephNamespace returns the namespace of the backing CephCluster.
func (sc *StorageCluster) CephNamespace() string {
	if sc == nil || sc.Spec.Ceph == nil || sc.Spec.Ceph.Namespace == "" {
		return DefaultCephNamespace
	}
	return sc.Spec.Ceph.Namespace
}

// CephName returns the name of the backing CephCluster.
func (sc *StorageCluster) CephName() string {
	if sc == nil || sc.Spec.Ceph == nil || sc.Spec.Ceph.Name == "" {
		return DefaultCephName
	}
	return sc.Spec.Ceph.Name
}

// GetNode returns the spec entry of the named node.
func (sc *StorageCluster) GetNode(name string) (StorageNode, bool) {
	for _, n := range sc.Spec.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return StorageNode{}, false
}

// IsProvisioned returns whether the backing storage is installed by the StorageCluster.
func (sc *StorageCluster) IsProvisioned() bool {
	return sc != nil && sc.Spec.Ceph != nil && sc.Spec.Ceph.Provision != nil
}

// HasActiveRemoval returns whether a data disk has started leaving the storage.
func (sc *StorageCluster) HasActiveRemoval() bool {
	for _, r := range sc.Status.Removals {
		if r.Phase != StorageRemovalPending {
			return true
		}
	}
	return false
}

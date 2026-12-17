export interface StorageNode {
  name: string
  diskCount: number
}

export interface StorageOsd {
  id: string
  ready: boolean
}

export interface StorageNodeStatus {
  name: string
  flavor?: string
  devices?: string[]
  osds?: StorageOsd[]
}

export interface StorageCapacity {
  bytesTotal?: number
  bytesUsed?: number
  bytesAvailable?: number
  lastUpdated?: string
}

export interface CephProvisionSpec {
  replicaSize?: number
  objectStore?: boolean
}

export interface CephStorageSpec {
  namespace?: string
  name?: string
  // Present when the Ceph cluster is installed by the storage cluster
  provision?: CephProvisionSpec
}

export type StorageRemovalPhase = 'Pending' | 'Draining' | 'Purging' | 'Wiping'

export interface StorageDiskRemoval {
  node: string
  device: string
  osdId?: string
  wipe?: boolean
  phase: StorageRemovalPhase
  message?: string
}

export interface StorageTaintedNode {
  node: string
  // Taints no toleration of the storage daemons names, each as key:effect
  taints?: string[]
}

export type StorageDeletionPolicy = 'Retain' | 'Destroy'

export interface StorageClusterItem {
  storageClusterId: string
  clusterId: string
  type: string
  deletionPolicy: string
  ceph?: CephStorageSpec
  nodes: StorageNode[]
  wipeRemovedDisks: boolean
  phase: string
  message: string
  health: string
  capacity: StorageCapacity
  nodeStatus: StorageNodeStatus[]
  removals: StorageDiskRemoval[]
  taintedNodes: StorageTaintedNode[]
  creationTime: string
  updateTime: string
}

export interface CreateStorageClusterPayload {
  name: string
  clusterId: string
  type: string
  ceph?: CephStorageSpec
  nodes?: StorageNode[]
}

export interface PatchStorageClusterPayload {
  nodes?: StorageNode[]
  wipeRemovedDisks?: boolean
  // Whether this change of the nodes adds the data disks asked of tainted nodes
  tolerateNodeTaints?: boolean
}

export interface StorageCandidateNode {
  nodeId: string
  flavorId: string
  dataDiskCount: number
  dataDiskBytes: number
  dataDiskType: string
  usedDiskCount: number
  storageClusterId: string
}

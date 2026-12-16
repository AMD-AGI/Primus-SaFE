import request from '@/services/request'
import type {
  StorageClusterItem,
  CreateStorageClusterPayload,
  PatchStorageClusterPayload,
  StorageCandidateNode,
  StorageDeletionPolicy,
} from './type'

export const getStorageClusters = (params?: {
  clusterId?: string
}): Promise<{ items: StorageClusterItem[]; totalCount: number }> =>
  request.get('/storageclusters', { params })

export const getStorageCluster = (id: string): Promise<StorageClusterItem> =>
  request.get(`/storageclusters/${id}`)

export const addStorageCluster = (
  data: CreateStorageClusterPayload,
): Promise<{ storageClusterId: string }> => request.post('/storageclusters', data)

export const editStorageCluster = (id: string, data: PatchStorageClusterPayload) =>
  request.patch(`/storageclusters/${id}`, data)

// Retain keeps the backing storage; Destroy removes it together with its data
export const deleteStorageCluster = (id: string, deletionPolicy: StorageDeletionPolicy) =>
  request.delete(`/storageclusters/${id}`, { params: { deletionPolicy } })

// Nodes of a cluster with the data disks of their flavor and the disks already given to storage
export const getStorageNodes = (
  clusterId: string,
): Promise<{ items: StorageCandidateNode[]; totalCount: number }> =>
  request.get(`/clusters/${clusterId}/storagenodes`)

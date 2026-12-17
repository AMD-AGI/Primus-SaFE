import type {
  StorageCandidateNode,
  StorageClusterItem,
  StorageDiskRemoval,
  StorageNode,
} from '@/services'

export interface StorageNodeRow {
  nodeId: string
  flavorId: string
  dataDiskCount: number
  dataDiskBytes: number
  dataDiskType: string
  // Data disks the node already gives to this storage cluster
  givenDiskCount: number
  // Another storage cluster that already uses data disks of the node
  otherStorageClusterId: string
  // Disk count requested for the node when the rows were built
  requestedDiskCount: number
  // Taints of the node no toleration of the storage daemons names, each as key:effect
  taints: string[]
  diskCount: number
}

// Tag type of a storage cluster phase
export function phaseTagType(phase?: string): 'success' | 'warning' | 'danger' | 'info' {
  switch (phase) {
    case 'Ready':
      return 'success'
    case 'Scaling':
    case 'Creating':
    case 'Deleting':
      return 'warning'
    case 'Failed':
      return 'danger'
    default:
      return 'info'
  }
}

// Tag type of a backend health value such as HEALTH_OK
export function healthTagType(health?: string): 'success' | 'warning' | 'danger' | 'info' {
  switch (health) {
    case 'HEALTH_OK':
      return 'success'
    case 'HEALTH_WARN':
      return 'warning'
    case 'HEALTH_ERR':
      return 'danger'
    default:
      return 'info'
  }
}

// Bytes as a binary-unit string, e.g. 14.6 TiB
export function formatBinaryBytes(bytes?: number): string {
  if (!bytes || bytes <= 0) return '-'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let size = bytes
  let idx = 0
  while (size >= 1024 && idx < units.length - 1) {
    size /= 1024
    idx++
  }
  return `${size >= 100 ? Math.round(size) : Math.round(size * 10) / 10} ${units[idx]}`
}

// Share of the raw capacity in use, 0-100
export function usedPercent(storage: Pick<StorageClusterItem, 'capacity'>): number {
  const total = storage.capacity?.bytesTotal ?? 0
  if (total <= 0) return 0
  return Math.min(100, Math.round(((storage.capacity?.bytesUsed ?? 0) / total) * 100))
}

// Number of devices and of running storage daemons across the nodes of a storage cluster
export function countDisks(storage: Pick<StorageClusterItem, 'nodeStatus'>) {
  let devices = 0
  let readyOsds = 0
  for (const node of storage.nodeStatus ?? []) {
    devices += node.devices?.length ?? 0
    readyOsds += (node.osds ?? []).filter((osd) => osd.ready).length
  }
  return { devices, readyOsds }
}

// Rows of the node table: every node of the cluster with the disk count requested for it.
// Without a storage cluster the rows describe a new one and start at zero disks.
export function buildNodeRows(
  candidates: StorageCandidateNode[],
  storage?: StorageClusterItem,
): StorageNodeRow[] {
  const requested = new Map((storage?.nodes ?? []).map((n) => [n.name, n.diskCount]))
  const given = new Map((storage?.nodeStatus ?? []).map((n) => [n.name, n.devices?.length ?? 0]))
  const tainted = new Map((storage?.taintedNodes ?? []).map((n) => [n.node, n.taints ?? []]))
  return candidates.map((c) => {
    const givenDiskCount = given.get(c.nodeId) ?? 0
    const requestedDiskCount = requested.get(c.nodeId) ?? givenDiskCount
    const usedByOther =
      c.storageClusterId && c.storageClusterId !== storage?.storageClusterId && c.usedDiskCount > 0
    return {
      nodeId: c.nodeId,
      flavorId: c.flavorId,
      dataDiskCount: c.dataDiskCount,
      dataDiskBytes: c.dataDiskBytes,
      dataDiskType: c.dataDiskType,
      givenDiskCount,
      otherStorageClusterId: usedByOther ? c.storageClusterId : '',
      requestedDiskCount,
      taints: tainted.get(c.nodeId) ?? [],
      diskCount: requestedDiskCount,
    }
  })
}

// Whether the disk count of a row can be changed
export function isRowSelectable(row: StorageNodeRow): boolean {
  return row.dataDiskCount > 0 && !row.otherStorageClusterId
}

// The highest disk count a row can be set to. Unless tainted nodes are included, a tainted node is not
// given more data disks than it gives or was asked for
export function rowMaxDiskCount(row: StorageNodeRow, tolerateTaints = true): number {
  const max = Math.max(row.dataDiskCount, row.givenDiskCount)
  if (tolerateTaints || !row.taints.length) return max
  return Math.min(max, Math.max(row.givenDiskCount, row.requestedDiskCount))
}

// Brings the rows of tainted nodes back within their limit once tainted nodes are no longer included
export function clampTaintedRows(rows: StorageNodeRow[]) {
  for (const row of rows) {
    row.diskCount = Math.min(row.diskCount, rowMaxDiskCount(row, false))
  }
}

// Number of tainted nodes the rows add data disks on
export function countTaintedAdditions(rows: StorageNodeRow[]): number {
  return rows.filter((row) => row.taints.length && row.diskCount > row.givenDiskCount).length
}

// The highest disk count among the selectable rows of a flavor
export function flavorDiskCount(rows: StorageNodeRow[], flavorId: string): number {
  return rows
    .filter((row) => row.flavorId === flavorId && isRowSelectable(row))
    .reduce((count, row) => Math.max(count, row.diskCount), 0)
}

// Sets the disk count of every selectable row of a flavor, kept within the limits of each row
export function applyFlavorDiskCount(
  rows: StorageNodeRow[],
  flavorId: string,
  diskCount: number,
  tolerateTaints = true,
) {
  for (const row of rows) {
    if (row.flavorId !== flavorId || !isRowSelectable(row)) continue
    const max = Math.min(row.dataDiskCount, rowMaxDiskCount(row, tolerateTaints))
    row.diskCount = Math.min(max, Math.max(0, diskCount))
  }
}

// The nodes sent to the API: every row that gives at least one data disk, the rows of the nodes of
// the storage cluster that give up all of theirs, and the nodes of the storage cluster without a row
export function toStorageNodes(
  rows: StorageNodeRow[],
  existing: StorageNode[] = [],
): StorageNode[] {
  const listed = new Set(rows.map((row) => row.nodeId))
  const members = new Set(existing.map((node) => node.name))
  return [
    ...rows
      .filter((row) => row.diskCount > 0 || members.has(row.nodeId))
      .map((row) => ({ name: row.nodeId, diskCount: row.diskCount })),
    ...existing.filter((node) => !listed.has(node.name)),
  ]
}

// Whether the rows request something different from the nodes of the storage cluster
export function hasNodeChanges(rows: StorageNodeRow[], existing: StorageNode[] = []): boolean {
  const requested = new Map(existing.map((n) => [n.name, n.diskCount]))
  return rows.some((row) => row.diskCount !== (requested.get(row.nodeId) ?? 0))
}

// Data disks and raw bytes the rows add on top of what the nodes already give
export function summarizeAddition(rows: StorageNodeRow[]) {
  let disks = 0
  let bytes = 0
  let nodes = 0
  for (const row of rows) {
    const added = row.diskCount - row.givenDiskCount
    if (added <= 0) continue
    disks += added
    bytes += added * row.dataDiskBytes
    nodes++
  }
  return { disks, bytes, nodes }
}

// Data disks and raw bytes the rows take away from what the nodes already give
export function summarizeRemoval(rows: StorageNodeRow[]) {
  let disks = 0
  let bytes = 0
  let nodes = 0
  for (const row of rows) {
    const removed = row.givenDiskCount - row.diskCount
    if (removed <= 0) continue
    disks += removed
    bytes += removed * row.dataDiskBytes
    nodes++
  }
  return { disks, bytes, nodes }
}

// Whether a data disk removal has started changing the storage; the nodes cannot be edited meanwhile
export function hasActiveRemoval(storage?: Pick<StorageClusterItem, 'removals'>): boolean {
  return (storage?.removals ?? []).some((removal) => removal.phase !== 'Pending')
}

// What a data disk removal is doing at its current step
export function removalStepText(removal: StorageDiskRemoval): string {
  switch (removal.phase) {
    case 'Draining':
      return 'Moving data to the other data disks'
    case 'Purging':
      return 'Removing the storage daemon'
    case 'Wiping':
      return 'Erasing the data disk'
    default:
      return 'Waiting'
  }
}

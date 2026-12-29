// What the console's search finds: the pages of its menus and of the user card, and the workloads
// and nodes whose names hold the query.
import { getWorkloadsList } from '@/services/workload'
import { getNodesList } from '@/services/nodes'
import { KindPathMap, type WorkloadKind } from '@/services/workload/type'
import type { MenuEntry, MenuSection } from './consoleMenu'

export interface SearchHit {
  key: string
  name: string
  // Shown at the right: a page's group, a workload's kind, a node's phase.
  detail: string
  path: string
}

export interface SearchResults {
  workloads: SearchHit[]
  nodes: SearchHit[]
}

const REMOTE_LIMIT = 5
const SILENT = { silentErrors: true }

const pageHits = (items: MenuEntry[], group: string, parent = ''): SearchHit[] =>
  items.flatMap((item) => {
    const name = parent ? `${parent} · ${item.name}` : item.name
    if (item.children?.length) return pageHits(item.children, group, name)
    return item.index.startsWith('/')
      ? [{ key: item.index, name, detail: group, path: item.index }]
      : []
  })

// Every page of the views once, in their order, including those opened from the Homepage and the
// user card: a page both views have is found under its first group.
export function searchablePages(views: MenuSection[][]): SearchHit[] {
  const hits = views.flat().flatMap((section) => pageHits(section.items, section.title ?? ''))
  const seen = new Set<string>()
  return hits.filter((hit) => !seen.has(hit.path) && seen.add(hit.path))
}

export const matchPages = (pages: SearchHit[], query: string): SearchHit[] => {
  const q = query.trim().toLowerCase()
  if (!q) return []
  return pages.filter(
    (page) => page.name.toLowerCase().includes(q) || page.detail.toLowerCase().includes(q),
  )
}

interface WorkloadRow {
  workloadId: string
  displayName?: string
  kind?: string
  groupVersionKind?: { kind?: string }
}

// A workload of a kind the console has no page for is left out: there is nowhere to open it.
export const workloadHit = (row: WorkloadRow): SearchHit[] => {
  const kind = row.groupVersionKind?.kind || row.kind || ''
  const base = KindPathMap[kind as WorkloadKind]
  if (!base) return []
  const path = `${base}/detail?id=${encodeURIComponent(row.workloadId)}`
  return [
    {
      key: `workload:${row.workloadId}`,
      name: row.displayName || row.workloadId,
      detail: kind,
      path,
    },
  ]
}

interface NodeRow {
  nodeId: string
  nodeName?: string
  phase?: string
}

export const nodeHit = (row: NodeRow): SearchHit => ({
  key: `node:${row.nodeId}`,
  name: row.nodeName || row.nodeId,
  detail: row.phase ?? '',
  path: `/nodedetail?id=${encodeURIComponent(row.nodeId)}`,
})

// The workloads of the current workspace whose ID holds the query, as the Name/ID field of the
// workload pages searches: an ID starts with the workload's name, and `description` matches the
// description only. The nodes are those the Nodes page would list: all of them for a system admin,
// those of the current workspace for anyone else. A list that cannot be read comes back empty, so
// the other still shows.
export async function searchRemote(
  query: string,
  scope: { workspaceId?: string; allNodes: boolean },
): Promise<SearchResults> {
  const [workloads, nodes] = await Promise.allSettled([
    getWorkloadsList(
      { workspaceId: scope.workspaceId, workloadId: query, limit: REMOTE_LIMIT },
      SILENT,
    ),
    getNodesList(
      {
        search: query,
        limit: REMOTE_LIMIT,
        ...(scope.allNodes ? {} : { workspaceId: scope.workspaceId }),
      },
      SILENT,
    ),
  ])
  return {
    workloads:
      workloads.status === 'fulfilled'
        ? ((workloads.value?.items ?? []) as WorkloadRow[]).flatMap(workloadHit)
        : [],
    nodes:
      nodes.status === 'fulfilled' ? ((nodes.value?.items ?? []) as NodeRow[]).map(nodeHit) : [],
  }
}

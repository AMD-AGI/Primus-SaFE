import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('@/services/workload', () => ({ getWorkloadsList: vi.fn() }))
vi.mock('@/services/nodes', () => ({ getNodesList: vi.fn() }))

import { getWorkloadsList } from '@/services/workload'
import { getNodesList } from '@/services/nodes'
import { KindPathMap } from '@/services/workload/type'
import { matchPages, nodeHit, searchablePages, searchRemote, workloadHit } from './globalSearch'
import type { MenuSection } from './consoleMenu'

const workloads = vi.mocked(getWorkloadsList)
const nodes = vi.mocked(getNodesList)

const entry = (index: string, name = index) => ({ index, name })
const user: MenuSection[] = [
  { index: 'top', items: [entry('/home', 'Homepage')] },
  {
    index: 'workloads',
    title: 'Workloads',
    items: [
      { ...entry('workloads-training', 'Training'), children: [entry('/training', 'PyTorch')] },
    ],
  },
  { index: 'homepage', items: [entry('/nodes', 'Nodes')], outside: 'homepage' },
  {
    index: 'account',
    title: 'Account',
    items: [entry('/settings', 'Settings')],
    outside: 'account',
  },
]
const admin: MenuSection[] = [
  {
    index: 'platform',
    title: 'Platform',
    items: [entry('/clusters', 'Clusters'), entry('/nodes', 'Nodes')],
  },
]

describe('the pages search finds', () => {
  const pages = searchablePages([user, admin])

  it('every page once, named under its parent, with its group, outside the menu too', () => {
    expect(pages.map((p) => [p.name, p.detail, p.path])).toEqual([
      ['Homepage', '', '/home'],
      ['Training · PyTorch', 'Workloads', '/training'],
      ['Nodes', '', '/nodes'],
      ['Settings', 'Account', '/settings'],
      ['Clusters', 'Platform', '/clusters'],
    ])
  })

  it('pages whose name or group holds the query, in any case', () => {
    expect(matchPages(pages, 'pytorch').map((p) => p.path)).toEqual(['/training'])
    expect(matchPages(pages, 'PLATFORM').map((p) => p.path)).toEqual(['/clusters'])
    expect(matchPages(pages, '  ')).toEqual([])
  })
})

describe('a workload or node found opens its detail page', () => {
  it('a workload by its kind, and none of a kind the console has no page for', () => {
    const [hit] = workloadHit({
      workloadId: 'job-1',
      displayName: 'my job',
      groupVersionKind: { kind: 'PyTorchJob' },
    })
    expect(hit).toEqual({
      key: 'workload:job-1',
      name: 'my job',
      detail: 'PyTorchJob',
      path: `${KindPathMap.PyTorchJob}/detail?id=job-1`,
    })
    expect(workloadHit({ workloadId: 'x', kind: 'Unknown' })).toEqual([])
  })

  it('a node by its id, named by its name', () => {
    expect(nodeHit({ nodeId: 'n 1', nodeName: 'gpu-01', phase: 'Ready' })).toEqual({
      key: 'node:n 1',
      name: 'gpu-01',
      detail: 'Ready',
      path: '/nodedetail?id=n%201',
    })
  })
})

describe('searchRemote', () => {
  beforeEach(() => {
    workloads.mockReset().mockResolvedValue({
      items: [{ workloadId: 'job-1', groupVersionKind: { kind: 'PyTorchJob' } }],
    })
    nodes.mockReset().mockResolvedValue({ items: [{ nodeId: 'n1', phase: 'Ready' }] })
  })

  it('looks in the current workspace, and in every node only for a system admin', async () => {
    await searchRemote('gpu', { workspaceId: 'ws-a', allNodes: false })
    expect(workloads).toHaveBeenCalledWith(
      { workspaceId: 'ws-a', description: 'gpu', limit: 5 },
      { silentErrors: true },
    )
    expect(nodes).toHaveBeenLastCalledWith(
      { search: 'gpu', limit: 5, workspaceId: 'ws-a' },
      { silentErrors: true },
    )
    await searchRemote('gpu', { workspaceId: 'ws-a', allNodes: true })
    expect(nodes).toHaveBeenLastCalledWith({ search: 'gpu', limit: 5 }, { silentErrors: true })
  })

  it('still shows the nodes when the workloads cannot be read', async () => {
    workloads.mockRejectedValue(new Error('500'))
    const found = await searchRemote('gpu', { workspaceId: 'ws-a', allNodes: false })
    expect(found.workloads).toEqual([])
    expect(found.nodes.map((n) => n.key)).toEqual(['node:n1'])
  })
})

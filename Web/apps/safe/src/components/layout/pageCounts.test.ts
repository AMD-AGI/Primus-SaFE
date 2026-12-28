import { beforeEach, describe, expect, it, vi } from 'vitest'
import { effectScope, ref } from 'vue'
import { flushPromises } from '@vue/test-utils'

vi.mock('@/services/faults', () => ({ getFaultsList: vi.fn() }))
vi.mock('@/services/alert', () => ({ getAlertSummary: vi.fn() }))
vi.mock('@/services/workspaceAccess', () => ({ listWorkspaceAccessRequests: vi.fn() }))

import { getFaultsList } from '@/services/faults'
import { getAlertSummary } from '@/services/alert'
import { listWorkspaceAccessRequests } from '@/services/workspaceAccess'
import { usePageCounts } from './pageCounts'

const faults = vi.mocked(getFaultsList)
const summary = vi.mocked(getAlertSummary)
const requests = vi.mocked(listWorkspaceAccessRequests)

const firing = { critical: 2, warning: 3, info: 0, other: 1 }

beforeEach(() => {
  faults.mockReset().mockResolvedValue({ items: [], totalCount: 4 } as never)
  summary.mockReset().mockResolvedValue({ firing } as never)
  requests.mockReset().mockResolvedValue({ items: [], totalCount: 2 })
})

const counting = async (pages: string[]) => {
  const shown = ref(pages)
  const counts = effectScope().run(() => usePageCounts(() => shown.value))!
  await flushPromises()
  return { shown, counts }
}

describe('usePageCounts', () => {
  it('counts the open faults and every firing alert, reading quietly', async () => {
    const { counts } = await counting(['/clusters', '/fault', '/alerts'])
    expect(counts.value).toEqual({ '/fault': 4, '/alerts': 6 })
    expect(faults).toHaveBeenCalledWith({ onlyOpen: true, limit: 1 }, { silentErrors: true })
    expect(summary).toHaveBeenCalledWith({}, { silentErrors: true })
  })

  it('counts the requests an approver may decide', async () => {
    const { counts } = await counting(['/settings', '/workspace-access/approvals'])
    expect(counts.value).toEqual({ '/workspace-access/approvals': 2 })
    expect(requests).toHaveBeenCalledWith('approver', { silentErrors: true })
  })

  it('reads only the pages shown, so a workspace admin is not asked for faults', async () => {
    const { counts } = await counting(['/workspace', '/alerts'])
    expect(counts.value).toEqual({ '/alerts': 6 })
    expect(faults).not.toHaveBeenCalled()
  })

  it('leaves out a count that cannot be read instead of showing zero', async () => {
    faults.mockRejectedValue(new Error('403'))
    const { counts } = await counting(['/fault', '/alerts'])
    expect(counts.value).toEqual({ '/alerts': 6 })
  })

  it('drops the counts and reads nothing once no counted page is shown', async () => {
    const { shown, counts } = await counting(['/fault'])
    shown.value = []
    await flushPromises()
    expect(counts.value).toEqual({})
    expect(faults).toHaveBeenCalledTimes(1)
  })
})

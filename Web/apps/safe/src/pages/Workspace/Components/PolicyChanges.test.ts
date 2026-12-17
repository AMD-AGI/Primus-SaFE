// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import type { ListPolicyAuditResp, PolicyAuditItem } from '@/services'

const listPolicyAudits = vi.fn()
vi.mock('@/services', () => ({
  listPolicyAudits: (...a: unknown[]) => listPolicyAudits(...a),
  getPolicyAudit: vi.fn(),
}))

import PolicyChanges from './PolicyChanges.vue'

const audit = (id: number, subject: string) =>
  ({
    id,
    action: 'set-member-policy',
    resourceName: subject,
    subjectUsers: [],
  }) as unknown as PolicyAuditItem

describe('PolicyChanges', () => {
  it('shows the response to the latest search when an earlier one arrives later', async () => {
    const pending: Record<string, (r: ListPolicyAuditResp) => void> = {}
    listPolicyAudits.mockImplementation(
      (p: { subject?: string }) =>
        new Promise((resolve) => {
          pending[p.subject ?? ''] = resolve
        }),
    )
    const wrapper = mount(PolicyChanges, {
      props: { workspaceId: 'ws-a' },
      global: { plugins: [ElementPlus], mocks: { $loadingText: '' } },
    })
    await wrapper.setProps({ subject: { user: 'bob', seq: 1 } })

    pending.bob({ items: [audit(2, 'ws-a/bob')], totalCount: 1 } as ListPolicyAuditResp)
    await flushPromises()
    pending['']({ items: [audit(1, 'ws-a/alice')], totalCount: 7 } as ListPolicyAuditResp)
    await flushPromises()

    const vm = wrapper.vm as unknown as {
      items: PolicyAuditItem[]
      total: number
      loading: boolean
    }
    expect(vm.items.map((i) => i.id)).toEqual([2])
    expect(vm.total).toBe(1)
    expect(vm.loading).toBe(false)
    wrapper.unmount()
  })
})

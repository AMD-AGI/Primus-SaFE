// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import type { PolicyItem } from '@/services'

const listPolicies = vi.fn()
vi.mock('@/services', () => ({
  listPolicies: (...a: unknown[]) => listPolicies(...a),
  putPolicy: vi.fn(),
  deletePolicy: vi.fn(),
  getPolicyReferences: vi.fn(),
}))
vi.mock('@/stores/user', () => ({
  useUserStore: () => ({ isManager: true, hasManagerAccess: true }),
}))
vi.mock('element-plus', async (importOriginal) => {
  const actual = await importOriginal<typeof import('element-plus')>()
  return {
    ...actual,
    ElMessage: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), warning: vi.fn() }),
  }
})

import TiersPanel from './TiersPanel.vue'

const tier = (resourceVersion: string, references: number): PolicyItem => ({
  name: 'gold',
  resourceVersion,
  generation: 1,
  creationTime: '',
  rules: { maxResources: { gpu: '8' } },
  labels: { 'primus-safe.amd.com/tier': 'true' },
  references,
})

type VM = {
  editVisible: boolean
  editPolicy?: PolicyItem
  openEdit: (p?: PolicyItem) => void
  onConflict: (name: string) => Promise<void>
}

const mountPanel = async () => {
  const wrapper = mount(TiersPanel, {
    global: { plugins: [ElementPlus], mocks: { $loadingText: '' } },
  })
  await flushPromises()
  return { wrapper, vm: wrapper.vm as unknown as VM }
}

describe('TiersPanel', () => {
  it('hands the dialog the tier read again after a conflict', async () => {
    listPolicies.mockResolvedValueOnce({ items: [tier('1', 3)] })
    const { wrapper, vm } = await mountPanel()
    vm.openEdit(tier('1', 3))

    listPolicies.mockResolvedValueOnce({ items: [tier('2', 4)] })
    await vm.onConflict('gold')
    expect(listPolicies).toHaveBeenCalledTimes(2)
    expect(vm.editVisible).toBe(true)
    expect(vm.editPolicy?.resourceVersion).toBe('2')
    expect(vm.editPolicy?.references).toBe(4)
    wrapper.unmount()
  })

  it('closes the dialog when the tier is gone', async () => {
    listPolicies.mockReset()
    listPolicies.mockResolvedValueOnce({ items: [tier('1', 3)] })
    const { wrapper, vm } = await mountPanel()
    vm.openEdit(tier('1', 3))

    listPolicies.mockResolvedValueOnce({ items: [] })
    await vm.onConflict('gold')
    expect(vm.editVisible).toBe(false)
    wrapper.unmount()
  })
})

// @vitest-environment jsdom
import { expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElPagination } from 'element-plus'
import ResetIcon from '@/components/icons/ResetIcon.vue'
import { getFaultsList } from '@/services'
import FaultsPage from './index.vue'

vi.mock('@/stores/cluster', () => ({ useClusterStore: () => ({ currentClusterId: 'test' }) }))
vi.mock('@/services', () => ({ getFaultsList: vi.fn() }))

it('requests the first page of open faults when filters are reset', async () => {
  const list = vi.mocked(getFaultsList).mockResolvedValue({ items: [], totalCount: 50 })
  const wrapper = mount(FaultsPage, {
    global: { plugins: [ElementPlus], mocks: { $loadingText: '' } },
  })
  await flushPromises()

  await wrapper.get('input[type="checkbox"]').setValue(false)
  wrapper.getComponent(ElPagination).vm.$emit('current-change', 2)
  expect(list.mock.lastCall?.[0].onlyOpen).toBe(false)
  expect(list.mock.lastCall?.[0].offset).toBeGreaterThan(0)

  await wrapper.getComponent(ResetIcon).trigger('click')
  expect(list.mock.lastCall?.[0]).toMatchObject({ onlyOpen: true, offset: 0 })
  wrapper.unmount()
})

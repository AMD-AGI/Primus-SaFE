// @vitest-environment jsdom
import { beforeEach, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElPagination, ElTable } from 'element-plus'
import ResetIcon from '@/components/icons/ResetIcon.vue'
import { getFault, getFaultsList } from '@/services'
import { faultRoute } from './faultView'
import FaultsPage from './index.vue'

const route = { query: {} as Record<string, string> }
vi.mock('vue-router', () => ({
  useRoute: () => route,
  useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
}))
vi.mock('@/stores/cluster', () => ({ useClusterStore: () => ({ currentClusterId: 'test' }) }))
vi.mock('@/services', () => ({ getFaultsList: vi.fn(), getFault: vi.fn() }))

const mountPage = () =>
  mount(FaultsPage, { global: { plugins: [ElementPlus], mocks: { $loadingText: '' } } })

beforeEach(() => {
  route.query = {}
  vi.mocked(getFaultsList).mockResolvedValue({ items: [], totalCount: 50 })
})

it('requests the first page of open faults when filters are reset', async () => {
  const list = vi.mocked(getFaultsList)
  const wrapper = mountPage()
  await flushPromises()

  await wrapper.get('input[type="checkbox"]').setValue(false)
  wrapper.getComponent(ElTable).vm.$emit('filter-change', { state: ['Open', 'Recovering'] })
  wrapper.getComponent(ElPagination).vm.$emit('current-change', 2)
  expect(list.mock.lastCall?.[0]).toMatchObject({ onlyOpen: false, state: 'Open,Recovering' })
  expect(list.mock.lastCall?.[0].offset).toBeGreaterThan(0)

  await wrapper.getComponent(ResetIcon).trigger('click')
  expect(list.mock.lastCall?.[0]).toMatchObject({ onlyOpen: true, offset: 0, state: undefined })
  wrapper.unmount()
})

// The interface takes several states and severities separated by commas, and one source.
it('sends the header filters to the interface', async () => {
  const list = vi.mocked(getFaultsList)
  const wrapper = mountPage()
  await flushPromises()

  const table = wrapper.getComponent(ElTable)
  table.vm.$emit('filter-change', { state: ['Open', 'Recovering'] })
  table.vm.$emit('filter-change', { source: ['alert'], severity: ['critical', 'warning'] })

  expect(list.mock.lastCall?.[0]).toMatchObject({
    offset: 0,
    source: 'alert',
    severity: 'critical,warning',
    state: 'Open,Recovering',
  })
  wrapper.unmount()
})

// The alert detail and the deliveries link here with faultRoute; the page must open what it names.
it('opens the fault a link names', async () => {
  route.query = (faultRoute('f-1') as { query: Record<string, string> }).query
  vi.mocked(getFault).mockResolvedValue({
    id: 'f-1',
    nodeId: 'gpu0001',
    alerts: [],
  } as unknown as Awaited<ReturnType<typeof getFault>>)
  const wrapper = mountPage()
  await flushPromises()

  expect(getFault).toHaveBeenCalledWith('f-1')
  wrapper.unmount()
})

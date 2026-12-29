// @vitest-environment jsdom
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'

const push = vi.fn()
vi.mock('vue-router', () => ({ useRouter: () => ({ push }) }))
vi.mock('./globalSearch', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./globalSearch')>()),
  searchRemote: vi.fn(),
}))

import { searchRemote } from './globalSearch'
import CommandPalette from './CommandPalette.vue'

const remote = vi.mocked(searchRemote)
const hit = (path: string, name: string) => ({ key: path, name, detail: '', path })

const openPalette = () =>
  mount(CommandPalette, {
    props: {
      modelValue: true,
      pages: [hit('/home', 'Homepage'), hit('/training', 'PyTorch')],
      suggestions: [hit('/home', 'Homepage'), hit('/training', 'PyTorch')],
      scope: { workspaceId: 'ws-a', allNodes: false },
    },
    global: { plugins: [ElementPlus], stubs: { ElDialog: { template: '<div><slot /></div>' } } },
  })

// jsdom lays nothing out and has no scrollIntoView, which the arrow keys call.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn()
})
beforeEach(() => {
  push.mockReset()
  remote
    .mockReset()
    .mockResolvedValue({ workloads: [hit('/training/detail?id=ab', 'ab')], nodes: [] })
})
afterEach(() => {
  vi.useRealTimers()
})

describe('CommandPalette keys', () => {
  it('opens the first row on Enter as soon as it opens', async () => {
    const wrapper = openPalette()
    await wrapper.find('input').trigger('keydown', { key: 'Enter' })
    expect(push).toHaveBeenCalledWith('/home')
  })

  it('moves with the arrow keys before opening', async () => {
    const wrapper = openPalette()
    const input = wrapper.find('input')
    await input.trigger('keydown', { key: 'ArrowDown' })
    await input.trigger('keydown', { key: 'Enter' })
    expect(push).toHaveBeenCalledWith('/training')
  })

  it('ignores the Enter that confirms the text of an input method', async () => {
    const wrapper = openPalette()
    await wrapper.find('input').trigger('keydown', { key: 'Enter', isComposing: true })
    expect(push).not.toHaveBeenCalled()
  })
})

describe('CommandPalette lookups', () => {
  it('drops the lookup of a longer text once the query is shortened within the delay', async () => {
    vi.useFakeTimers()
    const wrapper = openPalette()
    await wrapper.find('input').setValue('ab')
    await wrapper.find('input').setValue('a')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(remote).not.toHaveBeenCalled()
    expect(wrapper.text()).not.toContain('Workloads')
  })

  it('shows the workloads found for the latest query', async () => {
    vi.useFakeTimers()
    const wrapper = openPalette()
    await wrapper.find('input').setValue('ab')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(remote).toHaveBeenCalledWith('ab', { workspaceId: 'ws-a', allNodes: false })
    expect(wrapper.text()).toContain('Workloads')
  })
})

// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'

const push = vi.fn()
vi.mock('vue-router', () => ({
  useRoute: () => ({ path: '/home' }),
  useRouter: () => ({ push, replace: vi.fn() }),
}))

const user = vi.hoisted(() => ({ hasManagerAccess: false }))
const list = vi.hoisted(() => ({ items: [] as { workspaceId: string; workspaceName: string }[] }))
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))
vi.mock('@/stores/workspace', () => ({
  useWorkspaceStore: () => ({
    items: list.items,
    isFetched: true,
    currentWorkspaceId: undefined,
    currentScopes: undefined,
    fetchWorkspace: vi.fn(),
  }),
}))

import WorkspaceSelect from './WorkspaceSelect.vue'

const openList = async () => {
  const wrapper = mount(WorkspaceSelect, {
    global: { plugins: [ElementPlus] },
    attachTo: document.body,
  })
  await wrapper.find('.el-select__wrapper').trigger('click')
  await flushPromises()
  return wrapper
}

const requestEntry = (wrapper: Awaited<ReturnType<typeof openList>>) =>
  wrapper.findAll('button').find((b) => b.text() === 'Request workspace access')

describe('WorkspaceSelect access request entry', () => {
  it.each([
    [
      'a list with the default workspace',
      [{ workspaceId: 'ws-default', workspaceName: 'default' }],
    ],
    ['an empty list', []],
  ])(
    'opens the access request page from under %s for a user who is not a system administrator',
    async (_, items) => {
      user.hasManagerAccess = false
      list.items = items
      push.mockClear()
      const wrapper = await openList()

      await requestEntry(wrapper)?.trigger('click')
      expect(push).toHaveBeenCalledWith('/workspace-access')
      wrapper.unmount()
    },
  )

  it('is not offered to a system administrator', async () => {
    user.hasManagerAccess = true
    list.items = []
    const wrapper = await openList()
    expect(requestEntry(wrapper)).toBeUndefined()
    wrapper.unmount()
  })
})

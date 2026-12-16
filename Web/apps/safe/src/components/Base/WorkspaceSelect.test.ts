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
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))
vi.mock('@/stores/workspace', () => ({
  useWorkspaceStore: () => ({
    items: [],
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

describe('WorkspaceSelect with no workspace', () => {
  it('offers the access request page to a user who is not a system administrator', async () => {
    const wrapper = await openList()
    expect(wrapper.text()).toContain('No workspace yet')

    const request = wrapper.findAll('button').find((b) => b.text() === 'Request access')
    await request?.trigger('click')
    expect(push).toHaveBeenCalledWith('/workspace-access')
    wrapper.unmount()
  })

  it('keeps the plain empty list for a system administrator', async () => {
    user.hasManagerAccess = true
    const wrapper = await openList()
    expect(wrapper.text()).not.toContain('Request access')
    wrapper.unmount()
  })
})

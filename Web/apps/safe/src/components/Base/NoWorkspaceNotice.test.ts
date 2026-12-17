// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'

const push = vi.fn()
vi.mock('vue-router', () => ({ useRouter: () => ({ push }) }))

const user = vi.hoisted(() => ({
  hasManagerAccess: false,
  envs: { identityConsoleUrl: '/identity' },
}))
const workspaces = vi.hoisted(() => ({
  isFetched: true,
  items: [] as { workspaceId: string }[],
}))
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))
vi.mock('@/stores/workspace', () => ({ useWorkspaceStore: () => workspaces }))

import NoWorkspaceNotice from './NoWorkspaceNotice.vue'

const render = () => mount(NoWorkspaceNotice, { global: { plugins: [ElementPlus] } })

describe('NoWorkspaceNotice', () => {
  it('sends a user without a workspace to the access request page', async () => {
    const wrapper = render()
    expect(wrapper.text()).toContain('You have no workspace yet')
    expect(wrapper.text()).toContain('View teams')

    const request = wrapper.findAll('button').find((b) => b.text() === 'Request workspace access')
    await request?.trigger('click')
    expect(push).toHaveBeenCalledWith('/workspace-access')
  })

  it('shows nothing to a user who has a workspace, or to a system administrator', () => {
    workspaces.items = [{ workspaceId: 'ws-a' }]
    expect(render().text()).toBe('')

    workspaces.items = []
    user.hasManagerAccess = true
    expect(render().text()).toBe('')
  })
})

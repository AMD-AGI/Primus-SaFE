// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { AxiosError, type AxiosResponse } from 'axios'

const getEffectivePolicy = vi.fn()
vi.mock('@/services', () => ({
  getEffectivePolicy: (...a: unknown[]) => getEffectivePolicy(...a),
}))

const user = vi.hoisted(() => ({
  profile: { workspaces: [{ id: 'ws-a', name: 'ws-a' }] } as {
    workspaces: { id: string; name: string }[]
  },
  hasManagerAccess: false,
}))
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))
vi.mock('@/stores/workspace', () => ({
  useWorkspaceStore: () => ({
    items: [
      { workspaceId: 'ws-x', workspaceName: 'x' },
      { workspaceId: 'ws-y', workspaceName: 'y' },
    ],
    currentWorkspaceId: 'ws-y',
  }),
}))

import MyPolicies from './MyPolicies.vue'

describe('MyPolicies', () => {
  it('reads quietly and shows a failure inside the card', async () => {
    getEffectivePolicy.mockRejectedValue(
      new AxiosError('forbidden', '403', undefined, undefined, {
        status: 403,
        data: { errorMessage: 'no access' },
      } as AxiosResponse),
    )
    const wrapper = mount(MyPolicies, { global: { plugins: [ElementPlus] } })
    await flushPromises()
    expect(getEffectivePolicy).toHaveBeenCalledWith('ws-a', 'PyTorchJob', undefined, true)
    expect(wrapper.text()).toContain('Could not read your policies: no access')
    wrapper.unmount()
  })

  it('shows a runtime ceiling lifted by a policy as no limit', async () => {
    const resp = (seconds: number, policy: string) => ({
      teams: [],
      matched: [],
      lowUtilization: { allOf: [], oneOf: [] },
      idleTime: { value: '', policy: '' },
      maxRuntime: { seconds, policy },
      maxResources: {},
    })
    getEffectivePolicy.mockReset().mockResolvedValue(resp(0, 'tier-unlimited'))
    const wrapper = mount(MyPolicies, { global: { plugins: [ElementPlus] } })
    await flushPromises()
    const runtimeRow = () =>
      wrapper
        .findAll('tr')
        .find((r) => r.text().startsWith('Max runtime'))
        ?.text() ?? ''
    expect(runtimeRow()).toContain('no limit')
    expect(runtimeRow()).toContain('tier-unlimited')
    wrapper.unmount()

    getEffectivePolicy.mockReset().mockResolvedValue(resp(0, ''))
    const unset = mount(MyPolicies, { global: { plugins: [ElementPlus] } })
    await flushPromises()
    const unsetRow = unset.findAll('tr').find((r) => r.text().startsWith('Max runtime'))
    expect(unsetRow?.text()).not.toContain('no limit')
    unset.unmount()
  })

  it('lets a system administrator pick any workspace, starting at the current one', async () => {
    getEffectivePolicy.mockReset().mockRejectedValue(new Error('x'))
    user.profile = { workspaces: [] }
    user.hasManagerAccess = true
    const wrapper = mount(MyPolicies, { global: { plugins: [ElementPlus] } })
    await flushPromises()
    expect(wrapper.text()).not.toContain('You have no workspaces.')
    expect(getEffectivePolicy).toHaveBeenCalledWith('ws-y', 'PyTorchJob', undefined, true)
    wrapper.unmount()
  })
})

// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { AxiosError, type AxiosResponse } from 'axios'

const getEffectivePolicy = vi.fn()
vi.mock('@/services', () => ({
  getEffectivePolicy: (...a: unknown[]) => getEffectivePolicy(...a),
}))

vi.mock('@/stores/user', () => ({
  useUserStore: () => ({ profile: { workspaces: [{ id: 'ws-a', name: 'ws-a' }] } }),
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
})

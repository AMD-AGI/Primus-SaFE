// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'

const user = { hasManagerAccess: true }
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))

import PolicyPage from './index.vue'

const mountPage = () =>
  mount(PolicyPage, {
    global: {
      plugins: [ElementPlus],
      stubs: { TiersPanel: { template: '<div class="tiers" />' }, PolicyChanges: true },
    },
  })

describe('Policy page', () => {
  it('shows the tiers to everyone and the changes to system admins', () => {
    user.hasManagerAccess = true
    let wrapper = mountPage()
    expect(wrapper.find('.tiers').exists()).toBe(true)
    expect(wrapper.text()).toContain('Changes')
    wrapper.unmount()

    user.hasManagerAccess = false
    wrapper = mountPage()
    expect(wrapper.find('.tiers').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('Changes')
    wrapper.unmount()
  })
})

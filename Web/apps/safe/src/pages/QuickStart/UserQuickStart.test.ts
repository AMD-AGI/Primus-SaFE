// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

const drive = vi.fn()
vi.mock('driver.js', () => ({ driver: vi.fn(() => ({ drive })) }))
vi.mock('driver.js/dist/driver.css', () => ({}))

const replace = vi.fn()
const route = vi.hoisted(() => ({ path: '/userquickstart', query: {} as Record<string, string> }))
vi.mock('vue-router', () => ({ useRoute: () => route, useRouter: () => ({ replace }) }))

const user = vi.hoisted(() => ({
  shouldAutoShowUserQuickStart: false,
  markUserQuickStartSeen: vi.fn(),
}))
vi.mock('@/stores/user', () => ({ useUserStore: () => user }))

import UserQuickStart from './UserQuickStart.vue'

// The menu entries the tour points at, as the console's menu renders them.
const renderMenu = () => {
  document.body.innerHTML = ['menu-images', 'menu-training', 'menu-authoring', 'menu-secrets']
    .map((id) => `<li data-tour="${id}"></li>`)
    .join('')
}

const visit = async (query: Record<string, string>, seen: boolean) => {
  route.query = query
  user.shouldAutoShowUserQuickStart = !seen
  mount(UserQuickStart, {
    global: { stubs: { NoWorkspaceNotice: true } },
    attachTo: document.body,
  })
  await flushPromises()
}

beforeEach(() => {
  drive.mockReset()
  replace.mockReset()
  renderMenu()
})

describe('the user tour', () => {
  it('starts when asked with ?tour=1, for somebody who has seen it, and drops the request', async () => {
    await visit({ tour: '1', next: '/training' }, true)
    expect(drive).toHaveBeenCalledWith(0)
    expect(replace).toHaveBeenCalledWith({ query: { next: '/training' } })
  })

  it('shows the guide only on a plain visit by somebody who has seen it', async () => {
    await visit({}, true)
    expect(drive).not.toHaveBeenCalled()
    expect(replace).not.toHaveBeenCalled()
  })

  it("starts by itself on a regular user's first visit", async () => {
    await visit({}, false)
    expect(drive).toHaveBeenCalledWith(0)
  })
})

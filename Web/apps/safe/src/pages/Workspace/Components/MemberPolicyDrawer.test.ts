// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { AxiosError, type AxiosResponse } from 'axios'
import type { MemberPolicy, PolicyItem } from '@/services'

const putMemberPolicy = vi.fn()
vi.mock('@/services', () => ({
  putMemberPolicy: (...a: unknown[]) => putMemberPolicy(...a),
}))

vi.mock('element-plus', async (importOriginal) => {
  const actual = await importOriginal<typeof import('element-plus')>()
  return { ...actual, ElMessage: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn() }) }
})

import MemberPolicyDrawer from './MemberPolicyDrawer.vue'
import { listTiers } from './policyFormat'

const member: MemberPolicy = {
  user: 'alice',
  userName: 'Alice',
  teams: ['hyperloom'],
  inheritedTier: 'Advanced-1',
  privileges: ['long-run'],
  maxResources: { gpu: '16', gpuPolicy: 'advanced-1' },
}

const privileges: PolicyItem[] = [
  {
    name: 'no-idle',
    resourceVersion: '1',
    generation: 1,
    creationTime: '',
    rules: { idleTime: '-1' },
    privilege: { name: 'No idle timeout' },
    labels: { 'primus-safe.amd.com/privilege-grantable': 'workspace-admin' },
  },
  {
    name: 'long-run',
    resourceVersion: '1',
    generation: 1,
    creationTime: '',
    rules: { maxRuntime: { Train: -1 } },
    privilege: { name: 'Long runtime' },
  },
]

const tiers = listTiers([
  {
    name: 'advanced-2',
    resourceVersion: '1',
    generation: 1,
    creationTime: '',
    rules: { maxResources: { gpu: '32' } },
    tier: { name: 'Advanced-2' },
  },
])

const mountDrawer = async (isAdmin: boolean) => {
  const wrapper = mount(MemberPolicyDrawer, {
    props: {
      visible: true,
      workspaceId: 'ws-a',
      member,
      resourceVersion: '42',
      defaultTier: 'Basic',
      quotaFromPolicies: true,
      tiers,
      privilegePolicies: privileges,
      isAdmin,
    },
    global: { plugins: [ElementPlus] },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

const checkbox = (label: string) =>
  [...document.body.querySelectorAll('.el-checkbox')].find((el) => el.textContent?.includes(label))

describe('MemberPolicyDrawer', () => {
  it('lets a workspace manager change grantable privileges only', async () => {
    const wrapper = await mountDrawer(false)
    expect(checkbox('No idle timeout')?.classList.contains('is-disabled')).toBe(false)
    expect(checkbox('Long runtime')?.classList.contains('is-disabled')).toBe(true)
    wrapper.unmount()
  })

  it('saves the tier, the custom values only and the privileges', async () => {
    putMemberPolicy.mockResolvedValue(member)
    const wrapper = await mountDrawer(true)
    const vm = wrapper.vm as unknown as {
      tier: string
      form: { resources: Record<string, { custom: boolean; value: string }> }
      onSave: () => Promise<void>
    }
    vm.tier = 'Advanced-2'
    vm.form.resources.gpu = { custom: true, value: '24' }
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledWith('ws-a', 'alice', {
      tier: 'Advanced-2',
      personal: { maxResources: { gpu: '24' } },
      privileges: ['long-run'],
      resourceVersion: '42',
    })
    expect(wrapper.emitted('saved')).toHaveLength(1)
    wrapper.unmount()
  })

  it('does not save the values read before a conflict until the member is read again', async () => {
    putMemberPolicy.mockReset()
    putMemberPolicy.mockRejectedValue(
      new AxiosError('conflict', '409', undefined, undefined, {
        status: 409,
      } as AxiosResponse),
    )
    const wrapper = await mountDrawer(true)
    const vm = wrapper.vm as unknown as {
      tier: string
      stale: boolean
      onSave: () => Promise<void>
    }
    vm.tier = 'Advanced-2'
    await vm.onSave()
    expect(wrapper.emitted('conflict')).toEqual([['alice']])
    expect(wrapper.emitted('update:visible')).toBeUndefined()
    expect(vm.stale).toBe(true)

    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledTimes(1)

    putMemberPolicy.mockResolvedValue(member)
    await wrapper.setProps({
      member: { ...member, tier: 'Advanced-2', privileges: [] },
      resourceVersion: '43',
    })
    expect(vm.stale).toBe(false)
    expect(vm.tier).toBe('Advanced-2')
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenLastCalledWith('ws-a', 'alice', {
      tier: 'Advanced-2',
      personal: {},
      privileges: [],
      resourceVersion: '43',
    })
    wrapper.unmount()
  })

  it('treats only a 409 as a conflict', async () => {
    putMemberPolicy.mockReset()
    putMemberPolicy.mockRejectedValue(
      new AxiosError('bad request', '400', undefined, undefined, {
        status: 400,
      } as AxiosResponse),
    )
    const wrapper = await mountDrawer(true)
    const vm = wrapper.vm as unknown as { stale: boolean; onSave: () => Promise<void> }
    await vm.onSave()
    expect(wrapper.emitted('conflict')).toBeUndefined()
    expect(vm.stale).toBe(false)
    wrapper.unmount()
  })

  it('tells a workspace manager that custom values count against team totals', async () => {
    const manager = await mountDrawer(false)
    expect(document.body.textContent).toContain('counts against team totals')
    manager.unmount()
    const admin = await mountDrawer(true)
    expect(document.body.textContent).toContain('is not counted against team totals')
    admin.unmount()
  })
})

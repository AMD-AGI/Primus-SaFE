// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { AxiosError, type AxiosResponse } from 'axios'
import type { MemberPolicy } from '@/services'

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
  inheritedTier: 'advanced-1',
  maxResources: { gpu: '16', gpuPolicy: 'advanced-1' },
}

const tiers = listTiers([
  {
    name: 'advanced-2',
    resourceVersion: '1',
    generation: 1,
    creationTime: '',
    rules: { maxResources: { gpu: '32' } },
    labels: { 'primus-safe.amd.com/tier': 'true' },
  },
])

const mountDrawer = async (isAdmin: boolean, m: MemberPolicy = member) => {
  const wrapper = mount(MemberPolicyDrawer, {
    props: {
      visible: true,
      workspaceId: 'ws-a',
      member: m,
      resourceVersion: '42',
      defaultTier: 'Basic',
      quotaFromPolicies: true,
      tiers,
      isAdmin,
    },
    global: { plugins: [ElementPlus] },
    attachTo: document.body,
  })
  await flushPromises()
  return wrapper
}

describe('MemberPolicyDrawer', () => {
  it('saves the tier policy name and the personal exceptions only', async () => {
    putMemberPolicy.mockResolvedValue(member)
    const wrapper = await mountDrawer(true)
    const vm = wrapper.vm as unknown as {
      tier: string
      form: {
        resources: Record<string, { custom: boolean; value: string }>
        idle: { custom: boolean; value: string }
        lowUtilizationExempt: boolean
      }
      onSave: () => Promise<void>
    }
    vm.tier = 'advanced-2'
    vm.form.resources.gpu = { custom: true, value: '48' }
    vm.form.idle = { custom: true, value: '-1' }
    vm.form.lowUtilizationExempt = true
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledWith('ws-a', 'alice', {
      tier: 'advanced-2',
      personal: { maxResources: { gpu: '48' }, idleTime: '-1', lowUtilizationExempt: true },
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
    vm.tier = 'advanced-2'
    await vm.onSave()
    expect(wrapper.emitted('conflict')).toEqual([['alice']])
    expect(wrapper.emitted('update:visible')).toBeUndefined()
    expect(vm.stale).toBe(true)

    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledTimes(1)

    putMemberPolicy.mockResolvedValue(member)
    await wrapper.setProps({
      member: { ...member, tier: 'advanced-2' },
      resourceVersion: '43',
    })
    expect(vm.stale).toBe(false)
    expect(vm.tier).toBe('advanced-2')
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenLastCalledWith('ws-a', 'alice', {
      personal: {},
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

  it('says custom resource values are outside team totals', async () => {
    const wrapper = await mountDrawer(false)
    expect(document.body.textContent).toContain('not counted against team totals')
    wrapper.unmount()
  })

  it('lets a workspace manager change personal exceptions but not the tier', async () => {
    putMemberPolicy.mockReset()
    putMemberPolicy.mockResolvedValue(member)
    const wrapper = await mountDrawer(false)
    expect(document.body.textContent).toContain('Only system administrators change tiers.')
    expect(document.body.querySelector('.tier-group .el-radio-button.is-disabled')).not.toBeNull()
    const vm = wrapper.vm as unknown as {
      form: { resources: Record<string, { custom: boolean; value: string }> }
      onSave: () => Promise<void>
    }
    vm.form.resources.gpu = { custom: true, value: '24' }
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledWith('ws-a', 'alice', {
      personal: { maxResources: { gpu: '24' } },
      resourceVersion: '42',
    })
    wrapper.unmount()
  })

  it('keeps a tier not offered in the cluster, shown disabled, and does not send it back', async () => {
    putMemberPolicy.mockReset()
    putMemberPolicy.mockResolvedValue(member)
    const wrapper = await mountDrawer(true, { ...member, tier: 'other-cluster' })
    const disabled = document.body.querySelector('.tier-group .el-radio-button.is-disabled')
    expect(disabled?.textContent).toContain('other-cluster')
    const vm = wrapper.vm as unknown as {
      form: { resources: Record<string, { custom: boolean; value: string }> }
      onSave: () => Promise<void>
    }
    vm.form.resources.gpu = { custom: true, value: '24' }
    await vm.onSave()
    expect(putMemberPolicy).toHaveBeenCalledWith('ws-a', 'alice', {
      personal: { maxResources: { gpu: '24' } },
      resourceVersion: '42',
    })
    wrapper.unmount()
  })

  it('names tiers by their display name in the chain', async () => {
    const named = listTiers([
      { ...tiers[0].policy, annotations: { 'primus-safe.amd.com/display-name': 'GPU 32' } },
    ])
    const wrapper = mount(MemberPolicyDrawer, {
      props: {
        visible: true,
        workspaceId: 'ws-a',
        member: { ...member, tier: 'advanced-2' },
        quotaFromPolicies: true,
        tiers: named,
        isAdmin: true,
      },
      global: { plugins: [ElementPlus] },
      attachTo: document.body,
    })
    await flushPromises()
    expect(document.body.querySelector('.chain')?.textContent).toContain('Alice: GPU 32')
    wrapper.unmount()
  })
})

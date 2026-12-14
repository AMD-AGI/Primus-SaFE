// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { AxiosError, type AxiosResponse } from 'axios'
import type { PolicyItem, PolicyRules } from '@/services'

const putPolicy = vi.fn()
vi.mock('@/services', () => ({ putPolicy: (...args: unknown[]) => putPolicy(...args) }))

import PolicyEditDialog from './PolicyEditDialog.vue'

const policy = (rules: PolicyRules, labels?: Record<string, string>): PolicyItem => ({
  name: 'p',
  resourceVersion: '1',
  generation: 1,
  creationTime: '',
  rules,
  labels,
})

const mountDialog = async (p: PolicyItem) => {
  const wrapper = mount(PolicyEditDialog, {
    props: { visible: true, policy: p },
    global: { plugins: [ElementPlus] },
  })
  await flushPromises()
  return wrapper
}

describe('PolicyEditDialog', () => {
  it('takes the resource caps and runtime of a tier from its form', async () => {
    const wrapper = await mountDialog(
      policy({ maxResources: { gpu: '8', cpu: '64' }, maxRuntime: { Train: 7200, CICD: 43200 } }),
    )
    const rules = (wrapper.vm as unknown as { buildRules: () => PolicyRules }).buildRules()
    wrapper.unmount()
    expect(rules.maxResources).toEqual({ gpu: '8', cpu: '64' })
    expect(rules.maxRuntime).toEqual({ Train: 7200, CICD: 43200 })
  })

  it('saves the tier label with the order and cluster', async () => {
    putPolicy.mockResolvedValue({})
    const wrapper = await mountDialog(
      policy(
        { idleTime: '2h' },
        { 'primus-safe.amd.com/tier': 'true', 'primus-safe.amd.com/tier-order': '10' },
      ),
    )
    await (wrapper.vm as unknown as { onSave: () => Promise<void> }).onSave()
    wrapper.unmount()
    expect(putPolicy).toHaveBeenCalledWith('p', {
      resourceVersion: '1',
      rules: { idleTime: '2h' },
      labels: { 'primus-safe.amd.com/tier': 'true', 'primus-safe.amd.com/tier-order': '10' },
      annotations: {},
      expectReferences: undefined,
    })
  })

  it('does not save the version read before a conflict until the tier is read again', async () => {
    putPolicy.mockReset()
    putPolicy.mockRejectedValue(
      new AxiosError('conflict', '409', undefined, undefined, { status: 409 } as AxiosResponse),
    )
    const p = { ...policy({ idleTime: '2h' }), references: 3 }
    const wrapper = await mountDialog(p)
    const vm = wrapper.vm as unknown as { stale: boolean; onSave: () => Promise<void> }
    await vm.onSave()
    expect(wrapper.emitted('conflict')).toEqual([['p']])
    expect(wrapper.emitted('update:visible')).toBeUndefined()
    expect(vm.stale).toBe(true)
    await vm.onSave()
    expect(putPolicy).toHaveBeenCalledTimes(1)

    putPolicy.mockResolvedValue({})
    await wrapper.setProps({ policy: { ...p, resourceVersion: '2', references: 4 } })
    expect(vm.stale).toBe(false)
    await vm.onSave()
    expect(putPolicy).toHaveBeenLastCalledWith(
      'p',
      expect.objectContaining({ resourceVersion: '2', expectReferences: 4 }),
    )
    wrapper.unmount()
  })
})

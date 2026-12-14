// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import type { PolicyItem, PolicyRules } from '@/services'

vi.mock('@/services', () => ({ putPolicy: vi.fn() }))

import PolicyEditDialog from './PolicyEditDialog.vue'

const policy = (rules: PolicyRules): PolicyItem => ({
  name: 'p',
  resourceVersion: '1',
  generation: 1,
  creationTime: '',
  rules,
})

const buildRulesOf = async (mode: 'tier' | 'privilege', rules: PolicyRules) => {
  const wrapper = mount(PolicyEditDialog, {
    props: { visible: true, mode, policy: policy(rules) },
    global: { plugins: [ElementPlus] },
  })
  await flushPromises()
  const out = (wrapper.vm as unknown as { buildRules: () => PolicyRules }).buildRules()
  wrapper.unmount()
  return out
}

describe('PolicyEditDialog', () => {
  it('keeps the resource caps of a privilege, which its form does not show', async () => {
    const rules = await buildRulesOf('privilege', {
      maxResources: { gpu: '8' },
      maxRuntime: -1,
    })
    expect(rules.maxResources).toEqual({ gpu: '8' })
    expect(rules.maxRuntime).toBe(-1)
  })

  it('takes the resource caps of a tier from its form', async () => {
    const rules = await buildRulesOf('tier', { maxResources: { gpu: '8', cpu: '64' } })
    expect(rules.maxResources).toEqual({ gpu: '8', cpu: '64' })
  })
})

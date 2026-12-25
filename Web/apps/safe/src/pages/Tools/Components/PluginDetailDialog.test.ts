// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import ElementPlus from 'element-plus'

const getPlugin = vi.hoisted(() => vi.fn())
vi.mock('@/services/tools', () => ({
  getPlugin,
  getTool: vi.fn(),
  deletePlugin: vi.fn(),
  deleteTool: vi.fn(),
}))

import PluginDetailDialog from './PluginDetailDialog.vue'

const plugin = {
  id: 7,
  name: 'Example plugin',
  description: 'What it does',
  version: '1.0.0',
  tools: [{ id: 1, type: 'skill', version: '1.0.0', name: 'example-skill' }],
  is_public: true,
  status: 'active',
  created_at: '2026-01-02 03:04:05',
  updated_at: '2026-01-03 03:04:05',
}

let wrapper: VueWrapper | undefined
const open = async (answer: object) => {
  getPlugin.mockResolvedValue(answer)
  wrapper = mount(PluginDetailDialog, {
    props: { visible: false, pluginId: null },
    global: { plugins: [ElementPlus], stubs: { ElTeleport: { template: '<div><slot /></div>' } } },
  })
  await wrapper.setProps({ visible: true, pluginId: 7 })
  await flushPromises()
  return wrapper.text()
}

describe('PluginDetailDialog', () => {
  afterEach(() => wrapper?.unmount())

  it('shows a plugin whose answer has no resources list', async () => {
    const text = await open(plugin)
    expect(text).toContain('Example plugin')
    expect(text).toContain('example-skill')
    expect(text).toContain('Created: 2026-01-02')
    expect(text).not.toContain('Resources (')
  })

  it('lists the resources of a plugin that has them', async () => {
    const text = await open({
      ...plugin,
      resources: [{ id: 3, type: 'gpu', version: '2', name: 'one-gpu' }],
    })
    expect(text).toContain('Resources (1)')
    expect(text).toContain('one-gpu v2')
  })
})

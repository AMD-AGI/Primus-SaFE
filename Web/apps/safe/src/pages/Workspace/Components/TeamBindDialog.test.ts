// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { config, flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElMessage } from 'element-plus'

const updateWorkspaceTeams = vi.fn()
const getTeams = vi.fn()

vi.mock('@/services', () => ({
  updateWorkspaceTeams: (...a: unknown[]) => updateWorkspaceTeams(...a),
}))
vi.mock('@/services/teams', () => ({ getTeams: (...a: unknown[]) => getTeams(...a) }))
vi.mock('element-plus', async (importOriginal) => {
  const actual = await importOriginal<typeof import('element-plus')>()
  return { ...actual, ElMessage: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn() }) }
})

import TeamBindDialog from './TeamBindDialog.vue'

// Mounts the dialog for workspace dev-team, opens it and waits for the team list.
const mountDialog = async (bound: Record<string, 'member' | 'manager'> = {}) => {
  const wrapper = mount(TeamBindDialog, {
    props: { visible: false, workspaceId: 'dev-team', bound },
    global: { plugins: [ElementPlus], stubs: { ElTeleport: { template: '<div><slot /></div>' } } },
  })
  await wrapper.setProps({ visible: true })
  await flushPromises()
  return wrapper
}

type Dialog = Awaited<ReturnType<typeof mountDialog>>

// The Bind button of the footer.
const bindButton = (wrapper: Dialog) => wrapper.findAll('button').find((b) => b.text() === 'Bind')!

describe('TeamBindDialog', () => {
  beforeEach(() => {
    getTeams.mockReset().mockResolvedValue({ items: [] })
    updateWorkspaceTeams.mockReset().mockResolvedValue({ teams: [] })
    vi.mocked(ElMessage.success).mockReset()
  })

  it('loads the teams when it opens', async () => {
    await mountDialog()
    expect(getTeams).toHaveBeenCalledTimes(1)
  })

  it('asks for a team id when the identity service lists no teams', async () => {
    const wrapper = await mountDialog()
    expect(wrapper.find('input[placeholder="Team id"]').exists()).toBe(true)
    expect(bindButton(wrapper).attributes('disabled')).toBeDefined()
  })

  it('binds the typed team with the member role and reports success', async () => {
    const wrapper = await mountDialog()
    await wrapper.find('input[placeholder="Team id"]').setValue('ml-leads')
    expect(bindButton(wrapper).attributes('disabled')).toBeUndefined()

    await bindButton(wrapper).trigger('click')
    await flushPromises()

    expect(updateWorkspaceTeams).toHaveBeenCalledWith('dev-team', {
      add: [{ name: 'ml-leads', role: 'member' }],
    })
    expect(ElMessage.success).toHaveBeenCalledTimes(1)
    expect(wrapper.emitted('update:visible')?.at(-1)).toEqual([false])
    expect(wrapper.emitted('success')).toHaveLength(1)
  })

  it('refuses an id that is not a DNS label', async () => {
    const wrapper = await mountDialog()
    await wrapper.find('input[placeholder="Team id"]').setValue('Bad_Team')

    expect(wrapper.text()).toContain("Use lowercase letters, digits and '-'")
    expect(bindButton(wrapper).attributes('disabled')).toBeDefined()
    expect(updateWorkspaceTeams).not.toHaveBeenCalled()
  })

  it('does not rebind a team that is bound as a manager team', async () => {
    const wrapper = await mountDialog({ 'ml-leads': 'manager' })
    await wrapper.find('input[placeholder="Team id"]').setValue('ml-leads')

    expect(bindButton(wrapper).attributes('disabled')).toBeDefined()
  })

  it('binds a team chosen from the list of the identity service', async () => {
    getTeams.mockResolvedValue({
      items: [{ id: 'infra', displayName: 'Infra', description: '', memberCount: 3, managers: [] }],
    })
    const wrapper = await mountDialog()
    expect(wrapper.find('input[placeholder="Team id"]').exists()).toBe(false)

    wrapper.findComponent({ name: 'ElSelect' }).vm.$emit('update:modelValue', 'infra')
    await flushPromises()
    await bindButton(wrapper).trigger('click')
    await flushPromises()

    expect(updateWorkspaceTeams).toHaveBeenCalledWith('dev-team', {
      add: [{ name: 'infra', role: 'member' }],
    })
  })

  it('stays open without a success message when binding fails', async () => {
    // The error of the failed call is the request layer's to report; the dialog only stays open.
    config.global.config.errorHandler = () => {}
    updateWorkspaceTeams.mockRejectedValue(new Error('forbidden'))
    const wrapper = await mountDialog()
    await wrapper.find('input[placeholder="Team id"]').setValue('ml-leads')
    await bindButton(wrapper).trigger('click')
    await flushPromises()

    expect(ElMessage.success).not.toHaveBeenCalled()
    expect(wrapper.emitted('success')).toBeUndefined()
    expect(wrapper.emitted('update:visible')).toBeUndefined()
    config.global.config.errorHandler = undefined
  })

  it('closes on Cancel', async () => {
    const wrapper = await mountDialog()
    await wrapper
      .findAll('button')
      .find((b) => b.text() === 'Cancel')!
      .trigger('click')
    expect(wrapper.emitted('update:visible')?.at(-1)).toEqual([false])
  })
})

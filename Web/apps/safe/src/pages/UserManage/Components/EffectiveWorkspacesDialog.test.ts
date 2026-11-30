// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import type { UserSelfData } from '@/services'

const getUserEffectiveWorkspaces = vi.fn()
const getTeams = vi.fn()

vi.mock('@/services', () => ({
  getUserEffectiveWorkspaces: (...a: unknown[]) => getUserEffectiveWorkspaces(...a),
}))
vi.mock('@/services/teams', () => ({ getTeams: (...a: unknown[]) => getTeams(...a) }))

import EffectiveWorkspacesDialog from './EffectiveWorkspacesDialog.vue'

const user = { id: 'u1', name: 'User One' } as UserSelfData

// Mounts the dialog, opens it for the user and waits for the data to load.
const mountDialog = async (target: UserSelfData | null = user) => {
  const wrapper = mount(EffectiveWorkspacesDialog, {
    props: { visible: false, user: target },
    global: { plugins: [ElementPlus], stubs: { ElTeleport: { template: '<div><slot /></div>' } } },
  })
  await wrapper.setProps({ visible: true })
  await flushPromises()
  return wrapper
}

describe('EffectiveWorkspacesDialog', () => {
  beforeEach(() => {
    getUserEffectiveWorkspaces.mockReset().mockResolvedValue({
      workspaces: [
        { id: 'ws-a', name: 'Workspace A', sources: ['direct', 'team:t1'] },
        { id: 'ws-c', name: 'Workspace C', sources: ['default'] },
      ],
      managedWorkspaces: [
        { id: 'ws-a', name: 'Workspace A', sources: ['team:t1', 'group:ops'] },
        { id: 'ws-b', name: 'Workspace B', sources: ['direct'] },
      ],
    })
    getTeams.mockReset().mockResolvedValue({
      items: [{ id: 't1', displayName: 'ML Leads', description: '', memberCount: 4, managers: [] }],
    })
  })

  it('names the user in the title and loads the workspaces and the team names', async () => {
    const wrapper = await mountDialog()
    expect(getUserEffectiveWorkspaces).toHaveBeenCalledWith('u1')
    expect(getTeams).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain('Effective workspaces: User One')
  })

  it('lists one row per workspace with the manager role and every source once', async () => {
    const wrapper = await mountDialog()
    const rows = wrapper.findAll('tbody tr').map((r) => r.text())

    expect(rows).toHaveLength(3)
    const rowOf = (id: string) => rows.find((r) => r.includes(id))!
    expect(rowOf('ws-a')).toContain('manager')
    expect(rowOf('ws-a')).toContain('direct')
    expect(rowOf('ws-a')).toContain('team: ML Leads')
    expect(rowOf('ws-a')).toContain('group: ops')
    expect(rowOf('ws-a').match(/team: ML Leads/g)).toHaveLength(1)
    expect(rowOf('ws-b')).toContain('manager')
    expect(rowOf('ws-c')).toContain('member')
    expect(rowOf('ws-c')).toContain('default')
  })

  it('does not load anything without a user', async () => {
    await mountDialog(null)
    expect(getUserEffectiveWorkspaces).not.toHaveBeenCalled()
  })

  it('closes when the workspaces cannot be loaded', async () => {
    getUserEffectiveWorkspaces.mockRejectedValue(new Error('forbidden'))
    const wrapper = await mountDialog()
    expect(wrapper.emitted('update:visible')?.at(-1)).toEqual([false])
  })

  it('closes on Close', async () => {
    const wrapper = await mountDialog()
    await wrapper
      .findAll('button')
      .find((b) => b.text() === 'Close')!
      .trigger('click')
    expect(wrapper.emitted('update:visible')?.at(-1)).toEqual([false])
  })
})

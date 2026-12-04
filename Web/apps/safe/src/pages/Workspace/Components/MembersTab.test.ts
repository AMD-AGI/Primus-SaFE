// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElMessage, ElMessageBox } from 'element-plus'
import type { WorkspaceMembersResp } from '@/services'

const getWorkspaceMembers = vi.fn()
const getTeamMembers = vi.fn()
const updateWorkspaceTeams = vi.fn()

vi.mock('@/services', () => ({
  editUser: vi.fn(),
  getTeamMembers: (...a: unknown[]) => getTeamMembers(...a),
  getWorkspaceMembers: (...a: unknown[]) => getWorkspaceMembers(...a),
  patchWorkspaceAccessPolicy: vi.fn(),
  updateWorkspaceTeams: (...a: unknown[]) => updateWorkspaceTeams(...a),
}))
vi.mock('@/services/teams', () => ({ getTeams: vi.fn().mockResolvedValue({ items: [] }) }))

// The signed-in user the tab reads: system administrator, or manager of the workspace.
const userState = reactive({
  isManager: true,
  profile: { managedWorkspaces: [] as { id: string }[] },
  envs: null,
})
vi.mock('@/stores/user', () => ({ useUserStore: () => userState }))

vi.mock('element-plus', async (importOriginal) => {
  const actual = await importOriginal<typeof import('element-plus')>()
  return {
    ...actual,
    ElMessage: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn() }),
    ElMessageBox: { confirm: vi.fn() },
  }
})

import MembersTab from './MembersTab.vue'

const members: WorkspaceMembersResp = {
  users: [],
  groups: [],
  teams: [
    {
      id: 'ml-leads',
      displayName: 'ml-leads',
      role: 'member',
      memberCount: 12,
      source: 'team:ml-leads',
    },
    { id: 'infra', displayName: 'infra', role: 'manager', memberCount: 3, source: 'team:infra' },
  ],
}

// Mounts the tab for workspace dev-team and waits for the member list to load.
const mountTab = async () => {
  const wrapper = mount(MembersTab, {
    props: { workspaceId: 'dev-team' },
    global: {
      plugins: [ElementPlus],
      stubs: { teleport: true },
      mocks: { $loadingText: 'Loading' },
    },
  })
  await flushPromises()
  return wrapper
}

// Finds the buttons whose text is exactly label.
const buttons = (wrapper: Awaited<ReturnType<typeof mountTab>>, label: string) =>
  wrapper.findAll('button').filter((b) => b.text() === label)

describe('MembersTab team roles', () => {
  beforeEach(() => {
    getWorkspaceMembers.mockReset().mockResolvedValue(members)
    getTeamMembers.mockReset().mockResolvedValue({ items: [] })
    updateWorkspaceTeams.mockReset().mockResolvedValue({ teams: [] })
    vi.mocked(ElMessageBox.confirm)
      .mockReset()
      .mockResolvedValue('confirm' as never)
    vi.mocked(ElMessage.success).mockReset()
    userState.isManager = true
    userState.profile = { managedWorkspaces: [] }
  })

  it('offers the role actions to a system administrator, one per row by its role', async () => {
    const wrapper = await mountTab()
    expect(buttons(wrapper, 'Make manager')).toHaveLength(1)
    expect(buttons(wrapper, 'Make member')).toHaveLength(1)
  })

  it('offers no team binding action to a workspace manager who is not a system administrator', async () => {
    userState.isManager = false
    userState.profile = { managedWorkspaces: [{ id: 'dev-team' }] }
    const wrapper = await mountTab()
    expect(buttons(wrapper, 'Make manager')).toHaveLength(0)
    expect(buttons(wrapper, 'Make member')).toHaveLength(0)
    expect(buttons(wrapper, 'Bind team')).toHaveLength(0)
    expect(wrapper.text()).toContain('Teams')
  })

  it('states the impact, then makes a member team a manager team and reloads the list', async () => {
    const wrapper = await mountTab()
    expect(getWorkspaceMembers).toHaveBeenCalledTimes(1)

    await buttons(wrapper, 'Make manager')[0]!.trigger('click')
    await flushPromises()

    expect(ElMessageBox.confirm).toHaveBeenCalledTimes(1)
    expect(vi.mocked(ElMessageBox.confirm).mock.calls[0]![0]).toBe(
      'All 12 members of team ml-leads will become managers of workspace dev-team.',
    )
    expect(updateWorkspaceTeams).toHaveBeenCalledWith('dev-team', {
      add: [{ name: 'ml-leads', role: 'manager' }],
    })
    expect(ElMessage.success).toHaveBeenCalledTimes(1)
    expect(getWorkspaceMembers).toHaveBeenCalledTimes(2)
  })

  it('states the impact, then makes a manager team a member team', async () => {
    const wrapper = await mountTab()
    await buttons(wrapper, 'Make member')[0]!.trigger('click')
    await flushPromises()

    expect(vi.mocked(ElMessageBox.confirm).mock.calls[0]![0]).toBe(
      'Members of team infra will no longer be managers of workspace dev-team through this team.',
    )
    expect(updateWorkspaceTeams).toHaveBeenCalledWith('dev-team', {
      add: [{ name: 'infra', role: 'member' }],
    })
    expect(getWorkspaceMembers).toHaveBeenCalledTimes(2)
  })

  it('changes nothing when the confirmation is cancelled', async () => {
    vi.mocked(ElMessageBox.confirm).mockRejectedValue('cancel' as never)
    const wrapper = await mountTab()
    await buttons(wrapper, 'Make manager')[0]!.trigger('click')
    await flushPromises()

    expect(updateWorkspaceTeams).not.toHaveBeenCalled()
    expect(ElMessage.success).not.toHaveBeenCalled()
    expect(getWorkspaceMembers).toHaveBeenCalledTimes(1)
  })

  it('reports no success and keeps the list when the update fails', async () => {
    const error = vi.spyOn(console, 'error').mockImplementation(() => {})
    updateWorkspaceTeams.mockRejectedValue(new Error('forbidden'))
    const wrapper = await mountTab()
    await buttons(wrapper, 'Make manager')[0]!.trigger('click')
    await flushPromises()

    expect(updateWorkspaceTeams).toHaveBeenCalledTimes(1)
    expect(ElMessage.success).not.toHaveBeenCalled()
    expect(getWorkspaceMembers).toHaveBeenCalledTimes(1)
    error.mockRestore()
  })
})

describe('MembersTab team members', () => {
  beforeEach(() => {
    getWorkspaceMembers.mockReset().mockResolvedValue(members)
    getTeamMembers.mockReset()
    userState.isManager = false
    userState.profile = { managedWorkspaces: [{ id: 'dev-team' }] }
  })

  // Expands the first team row.
  const expandFirst = async (wrapper: Awaited<ReturnType<typeof mountTab>>) => {
    await wrapper.findAll('.el-table__expand-icon')[0]!.trigger('click')
    await flushPromises()
  }

  it('shows the member list of an expanded team to a workspace manager', async () => {
    getTeamMembers.mockResolvedValue({
      items: [
        {
          userId: 'u1',
          name: 'Alice',
          email: 'alice@example.com',
          preferredName: '',
          role: 'member',
        },
      ],
    })
    const wrapper = await mountTab()
    await expandFirst(wrapper)

    expect(getTeamMembers).toHaveBeenCalledWith('ml-leads')
    expect(wrapper.text()).toContain('alice@example.com')
  })

  it('explains who can see the members when the list is refused', async () => {
    getTeamMembers.mockRejectedValue({ response: { status: 403 } })
    const wrapper = await mountTab()
    await expandFirst(wrapper)

    expect(wrapper.text()).toContain('Member count: 12.')
    expect(wrapper.text()).toContain('managers of workspaces that bind it, and system administrators')
  })
})

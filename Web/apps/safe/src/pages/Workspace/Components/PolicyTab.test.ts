// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import type { MemberPoliciesResp, MemberPolicy, PolicyItem } from '@/services'

const getMemberPolicies = vi.fn()
const getWorkspaceMembers = vi.fn()
const listPolicies = vi.fn()
const batchMemberPolicies = vi.fn()
vi.mock('@/services', () => ({
  getMemberPolicies: (...a: unknown[]) => getMemberPolicies(...a),
  getWorkspaceMembers: (...a: unknown[]) => getWorkspaceMembers(...a),
  getTeamMembers: vi.fn(),
  listPolicies: (...a: unknown[]) => listPolicies(...a),
  batchMemberPolicies: (...a: unknown[]) => batchMemberPolicies(...a),
  putWorkspaceTiers: vi.fn(),
  putMemberPolicy: vi.fn(),
}))

vi.mock('@/stores/user', () => ({
  useUserStore: () => ({
    isManager: true,
    isReadonlyManager: false,
    hasManagerAccess: true,
    userId: 'admin',
    profile: { managedWorkspaces: [] },
  }),
}))

vi.mock('element-plus', async (importOriginal) => {
  const actual = await importOriginal<typeof import('element-plus')>()
  return {
    ...actual,
    ElMessage: Object.assign(vi.fn(), { success: vi.fn(), error: vi.fn(), warning: vi.fn() }),
  }
})

import PolicyTab from './PolicyTab.vue'

const users = Array.from({ length: 25 }, (_, i) => `u${String(i).padStart(2, '0')}`)
const memberOf = (user: string, over: Partial<MemberPolicy> = {}): MemberPolicy => ({
  user,
  userName: user,
  teams: [],
  maxResources: { gpu: '8' },
  ...over,
})
const resp = (items: MemberPolicy[], resourceVersion = '1'): MemberPoliciesResp => ({
  workspace: 'ws-a',
  cluster: 'c1',
  resourceVersion,
  teams: [],
  quotaFromPolicies: true,
  items,
})
const tier = (name: string, cluster?: string): PolicyItem => ({
  name,
  resourceVersion: '1',
  generation: 1,
  creationTime: '',
  rules: { maxResources: { gpu: '16' } },
  labels: {
    'primus-safe.amd.com/tier': 'true',
    ...(cluster ? { 'primus-safe.amd.com/tier-cluster': cluster } : {}),
  },
})

// Answers member-policies with the bound member u00 and, for named users, each of them.
const answerMembers = (rv = '1', bound = memberOf('u00', { tier: 'gold' })) =>
  getMemberPolicies.mockImplementation(async (_ws: string, named?: string[]) =>
    resp(named ? named.map((u) => (u === 'u00' ? bound : memberOf(u))) : [bound], rv),
  )

type TabVm = {
  tiers: { name: string }[]
  rows: { user: string; policy?: MemberPolicy; version?: string }[]
  page: number
  selected: { user: string }[]
  batchTier?: string
  drawerMember: MemberPolicy | null
  drawerVersion?: string
  drawerVisible: boolean
  openDrawer: (row: { user: string; policy?: MemberPolicy }) => void
  openBatch: () => void
  loadPage: () => Promise<void>
  onBatch: () => Promise<void>
  onConflict: (user: string) => Promise<void>
}

const mountTab = async () => {
  const wrapper = mount(PolicyTab, {
    props: { workspaceId: 'ws-a' },
    global: { plugins: [ElementPlus], mocks: { $loadingText: '' } },
  })
  await flushPromises()
  return { wrapper, vm: wrapper.vm as unknown as TabVm }
}

beforeEach(() => {
  vi.clearAllMocks()
  getWorkspaceMembers.mockResolvedValue({ users: users.map((id) => ({ id, name: id })) })
  listPolicies.mockImplementation(async (p: { type: string }) => ({
    items: p.type === 'tier' ? [tier('gold', 'c1'), tier('gold-c2', 'c2'), tier('silver')] : [],
  }))
  answerMembers()
})

describe('PolicyTab', () => {
  it('saves a member with the version it was read at, not a later one', async () => {
    const { wrapper, vm } = await mountTab()
    answerMembers('2')
    vm.page = 2
    await flushPromises()
    expect(vm.rows[1].version).toBe('1')
    expect(vm.rows[20].version).toBe('2')

    vm.openDrawer(vm.rows[1])
    expect(vm.drawerVersion).toBe('1')
    wrapper.unmount()
  })

  it('offers the tiers of the workspace cluster and reads members page by page', async () => {
    const { wrapper, vm } = await mountTab()
    expect(vm.tiers.map((t) => t.name)).toEqual(['gold', 'silver'])
    expect(getMemberPolicies).toHaveBeenLastCalledWith('ws-a', users.slice(1, 20))
    expect(vm.rows[20].policy).toBeUndefined()

    vm.page = 2
    await flushPromises()
    expect(getMemberPolicies).toHaveBeenLastCalledWith('ws-a', users.slice(20))
    expect(vm.rows[24].policy?.user).toBe('u24')
    wrapper.unmount()
  })

  it('sets the tier of the selected members and reads them again', async () => {
    batchMemberPolicies.mockResolvedValue({ results: [{ user: 'u01' }, { user: 'u02' }] })
    const { wrapper, vm } = await mountTab()
    vm.selected = [{ user: 'u01' }, { user: 'u02' }]
    vm.batchTier = 'silver'
    const calls = getMemberPolicies.mock.calls.length
    await vm.onBatch()
    expect(batchMemberPolicies).toHaveBeenCalledWith('ws-a', {
      users: ['u01', 'u02'],
      change: { tier: 'silver' },
    })
    expect(getMemberPolicies.mock.calls.length).toBeGreaterThan(calls)
    wrapper.unmount()
  })

  it('hands the drawer the member read again after a conflict', async () => {
    const { wrapper, vm } = await mountTab()
    vm.openDrawer(vm.rows[0])
    expect(vm.drawerMember?.tier).toBe('gold')

    answerMembers('2', memberOf('u00', { tier: 'silver' }))
    await vm.onConflict('u00')
    expect(vm.drawerVisible).toBe(true)
    expect(vm.drawerMember?.tier).toBe('silver')
    expect(vm.drawerVersion).toBe('2')
    wrapper.unmount()
  })

  it('sends Inherit as an empty tier and shows the option name, not the placeholder', async () => {
    batchMemberPolicies.mockResolvedValue({ results: [{ user: 'u01' }] })
    const { wrapper, vm } = await mountTab()
    expect(wrapper.text()).toContain('Default tierNone')
    vm.selected = [{ user: 'u01' }]
    vm.batchTier = ''
    await vm.onBatch()
    expect(batchMemberPolicies).toHaveBeenCalledWith('ws-a', {
      users: ['u01'],
      change: { tier: '' },
    })
    wrapper.unmount()
  })

  it('opens the batch dialog with no tier chosen and applies nothing until one is', async () => {
    const { wrapper, vm } = await mountTab()
    vm.batchTier = 'silver'
    vm.openBatch()
    expect(vm.batchTier).toBeUndefined()
    await vm.onBatch()
    expect(batchMemberPolicies).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('keeps the newer read of a page when an earlier one arrives later', async () => {
    const { wrapper, vm } = await mountTab()
    const pending: ((r: MemberPoliciesResp) => void)[] = []
    getMemberPolicies.mockImplementation(
      () => new Promise<MemberPoliciesResp>((resolve) => pending.push(resolve)),
    )
    vm.page = 2
    await flushPromises()
    void vm.loadPage()
    expect(pending).toHaveLength(2)

    const page2 = users.slice(20)
    pending[1](
      resp(
        page2.map((u) => memberOf(u, { tier: 'silver' })),
        '3',
      ),
    )
    await flushPromises()
    pending[0](
      resp(
        page2.map((u) => memberOf(u, { tier: 'gold' })),
        '2',
      ),
    )
    await flushPromises()
    expect(vm.rows[20].policy?.tier).toBe('silver')
    expect(vm.rows[20].version).toBe('3')
    wrapper.unmount()
  })
})

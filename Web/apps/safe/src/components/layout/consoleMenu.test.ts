import { beforeEach, describe, expect, it, vi } from 'vitest'
import { effectScope, reactive } from 'vue'

const user = vi.hoisted(() => ({
  state: null as null | {
    hasManagerAccess: boolean
    isManager: boolean
    profile: { managedWorkspaces: { id: string }[] }
  },
}))
const ws = vi.hoisted(() => ({
  state: null as null | { currentWorkspaceId: string; currentScopes: string[] },
}))
vi.mock('@/stores/user', () => ({ useUserStore: () => user.state }))
vi.mock('@/stores/workspace', () => ({
  useWorkspaceStore: () => ({
    get currentWorkspaceId() {
      return ws.state!.currentWorkspaceId
    },
    get currentScopes() {
      return ws.state!.currentScopes
    },
    isCurrentWorkspaceAdmin: () =>
      user.state!.profile.managedWorkspaces.some((w) => w.id === ws.state!.currentWorkspaceId),
  }),
}))
vi.mock('@/services/postTraining', () => ({ postTrainingIsOn: vi.fn(async () => false) }))

import {
  accountPages,
  inMenu,
  landingPage,
  leafEntries,
  useConsoleMenu,
  viewOfPage,
  type ConsoleMenu,
  type MenuEntry,
  type MenuSection,
} from './consoleMenu'

type Role = 'member' | 'workspace-admin' | 'system-admin'

const signIn = (role: Role) => {
  user.state = reactive({
    hasManagerAccess: role === 'system-admin',
    isManager: role === 'system-admin',
    profile: { managedWorkspaces: role === 'workspace-admin' ? [{ id: 'ws-a' }] : [] },
  })
  ws.state = reactive({
    currentWorkspaceId: 'ws-a',
    currentScopes: ['Train', 'Infer', 'Authoring', 'CICD', 'Ray', 'Sandbox'],
  })
  return effectScope().run(() => useConsoleMenu())!
}

const paths = (sections: MenuSection[]) =>
  sections.flatMap((s) => leafEntries(s.items)).map((e) => e.index)
const anchors = (sections: MenuSection[]) =>
  sections.flatMap((s) => leafEntries(s.items)).flatMap((e) => (e.dataTour ? [e.dataTour] : []))
const account = (sections: MenuSection[]) => accountPages(sections).map((e) => e.index)

beforeEach(() => {
  user.state = null
  ws.state = null
})

describe('who has an Admin view', () => {
  it('a member has none: Nodes, Alerts and access requests open from outside the menu, Users not at all', () => {
    const { hasAdminView, menu } = signIn('member')
    expect(hasAdminView.value).toBe(false)
    expect(inMenu(menu.value.user).map((s) => s.title)).toEqual([
      undefined,
      'Workloads',
      'Resources',
    ])
    expect(paths(inMenu(menu.value.user))).not.toEqual(expect.arrayContaining(['/nodes']))
    expect(paths(menu.value.user)).toEqual(expect.arrayContaining(['/home', '/nodes', '/alerts']))
    expect(account(menu.value.user)).toEqual([
      '/settings',
      '/manageapikeys',
      '/userquickstart?tour=1',
      '/workspace-access',
    ])
    expect(paths(menu.value.user)).not.toContain('/usermanage')
    expect(paths(menu.value.user)).not.toContain('/model-square')
  })

  it('a workspace admin manages the workspace and its requests from the User view, and lands on Workspaces in the Admin view', () => {
    const { hasAdminView, menu } = signIn('workspace-admin')
    expect(hasAdminView.value).toBe(true)
    expect(paths(inMenu(menu.value.user))).toContain('/workspace')
    expect(account(menu.value.user)).toContain('/workspace-access/approvals')
    expect(paths(menu.value.admin)).toEqual(
      expect.arrayContaining([
        '/workspace',
        '/policy',
        '/usermanage',
        '/workspace-access/approvals',
      ]),
    )
    expect(paths(menu.value.admin)).not.toContain('/clusters')
    expect(landingPage('admin', menu.value)).toBe('/workspace')
  })

  it('the manager of another workspace, who only decides its access requests, has none', () => {
    const { hasAdminView, menu } = signIn('workspace-admin')
    ws.state!.currentWorkspaceId = 'ws-b'
    expect(hasAdminView.value).toBe(false)
    expect(account(menu.value.user)).toContain('/workspace-access/approvals')
    expect(paths(menu.value.user)).not.toContain('/workspace')
  })

  it('a system admin runs the platform from the Admin view and lands on Clusters', () => {
    const { hasAdminView, menu } = signIn('system-admin')
    expect(hasAdminView.value).toBe(true)
    expect(landingPage('admin', menu.value)).toBe('/clusters')
    expect(landingPage('user', menu.value)).toBe('/home')
    expect(paths(menu.value.user)).not.toContain('/clusters')
    expect(paths(menu.value.user)).not.toContain('/workspace')
    expect(paths(menu.value.user)).toContain('/model-square')
    expect(paths(menu.value.admin)).not.toContain('/home')
  })
})

describe('the Workloads group', () => {
  const workloads = (sections: MenuSection[]) =>
    sections.find((s) => s.index === 'workloads')!.items

  const indexes = (items: MenuEntry[]) => items.map((e) => e.index)

  it('shows the page of each function the workspace turns on, then Bench and Datasync, and the other pages in More', () => {
    const { menu } = signIn('member')
    const items = workloads(menu.value.user)
    expect(indexes(items)).toEqual([
      '/infer',
      '/training',
      '/authoring',
      '/sandbox-workload',
      '/cicd',
      '/preflight/ws',
      '/download',
      'workloads-more',
    ])
    expect(indexes(items.at(-1)!.children!)).toEqual([
      '/infera',
      '/atom',
      '/sglang-router',
      '/rayjob',
      '/torchft',
      '/monarch',
    ])
  })

  it('gives a workspace kept for CICD its page at first sight, and no More', () => {
    const { menu } = signIn('member')
    ws.state!.currentScopes = ['CICD']
    expect(indexes(workloads(menu.value.user))).toEqual(['/cicd', '/preflight/ws', '/download'])
  })

  it('keeps in More only the pages whose function is on', () => {
    const { menu } = signIn('member')
    ws.state!.currentScopes = ['Infer']
    const items = workloads(menu.value.user)
    expect(indexes(items)).toEqual(['/infer', '/preflight/ws', '/download', 'workloads-more'])
    expect(indexes(items.at(-1)!.children!)).toEqual(['/infera', '/atom', '/sglang-router'])
  })
})

describe('the Quick Start tours find their menu entries in the view they open in', () => {
  it('the admin tour, on /quickstart in the Admin view', () => {
    const { menu } = signIn('system-admin')
    expect(paths(menu.value.admin)).toContain('/quickstart')
    expect(anchors(menu.value.admin)).toEqual(
      expect.arrayContaining([
        'menu-nodeflavors',
        'menu-secrets',
        'menu-nodes',
        'menu-clusters',
        'menu-workspace',
      ]),
    )
  })

  it('the user tour, opened from the user card, finds its entries in the menu', () => {
    const { menu } = signIn('system-admin')
    expect(account(menu.value.user)).toContain('/userquickstart?tour=1')
    // It points at the console's menu, so it opens there even from the Admin console.
    expect(viewOfPage('/userquickstart', 'admin', menu.value)).toBe('user')
    expect(anchors(inMenu(menu.value.user))).toEqual(
      expect.arrayContaining(['menu-images', 'menu-training', 'menu-authoring', 'menu-secrets']),
    )
  })
})

describe('viewOfPage', () => {
  const entry = (index: string) => ({ index, name: index })
  const menu: ConsoleMenu = {
    user: [
      { index: 'artifacts', title: 'Artifacts', items: [entry('/home'), entry('/secrets')] },
      { index: 'account', items: [entry('/settings'), entry('/approvals')], outside: 'account' },
    ],
    admin: [
      {
        index: 'platform',
        title: 'Platform',
        items: [
          entry('/nodes'),
          entry('/secrets'),
          entry('/approvals'),
          { ...entry('/addontemplate'), children: [entry('/addontemplate?type=helm')] },
        ],
      },
    ],
  }

  it.each([
    ['an Admin page opened from the User view', '/nodes', 'user', 'admin'],
    ['a User page opened from the Admin view', '/home', 'admin', 'user'],
    ['an entry whose index carries a query', '/addontemplate', 'user', 'admin'],
    ['a page both views list, from the User view', '/secrets', 'user', 'user'],
    ['a page both views list, from the Admin view', '/secrets', 'admin', 'admin'],
    ['a page no menu lists, such as a detail page', '/training/detail', 'admin', 'admin'],
    ['a page of the user card, from the Admin view', '/settings', 'admin', 'admin'],
    [
      'a page of the user card the Admin view lists too, from the User view',
      '/approvals',
      'user',
      'user',
    ],
  ] as const)('%s', (_, path, from, want) => {
    expect(viewOfPage(path, from, menu)).toBe(want)
  })
})

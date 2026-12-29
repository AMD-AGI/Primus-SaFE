// The console's sidebar menu: every page a person may open, sorted into the User view, where
// everyone works, and the Admin view, where the platform and its workspaces are run.
import { computed, ref, watch, type Component } from 'vue'
import { Coin, DocumentChecked, House, Tickets } from '@element-plus/icons-vue'
import { useUserStore } from '@/stores/user'
import { useWorkspaceStore } from '@/stores/workspace'
import { postTrainingIsOn } from '@/services/postTraining'
import type { ScopesKeys } from '@/services/base/type'
import { menuIcons } from './menuIcons'

export type ConsoleView = 'user' | 'admin'

export interface MenuEntry {
  index: string
  name: string
  icon?: {
    light: string
    dark: string
    active: string
  }
  elIcon?: Component
  canAccess?: boolean
  tooltip?: string
  dataTour?: string
  children?: MenuEntry[]
}

export interface MenuSection {
  // The index of the section's sub-menu. A section without a title lists its entries at the top level.
  index: string
  title?: string
  items: MenuEntry[]
}

export type ConsoleMenu = Record<ConsoleView, MenuSection[]>

const entryPath = (index: string) => index.split('?')[0]

export const leafEntries = (items: MenuEntry[]): MenuEntry[] =>
  items.flatMap((item) => (item.children?.length ? leafEntries(item.children) : [item]))

const pagesOf = (sections: MenuSection[]): string[] =>
  sections.flatMap((section) => leafEntries(section.items)).map((entry) => entryPath(entry.index))

const lists = (sections: MenuSection[], path: string) => pagesOf(sections).includes(path)

// The view a page opens in. A page both views list stays in the current one; a page neither lists,
// such as a detail page, keeps the view it was opened from.
export function viewOfPage(menuPath: string, current: ConsoleView, menu: ConsoleMenu): ConsoleView {
  if (lists(menu[current], menuPath)) return current
  const other: ConsoleView = current === 'user' ? 'admin' : 'user'
  return lists(menu[other], menuPath) ? other : current
}

// A view first opened in a visit shows the first of its landing pages the person's menu lists; a
// workspace admin cannot open /clusters.
const LANDING_PAGES: Record<ConsoleView, string[]> = {
  user: ['/home'],
  admin: ['/clusters', '/workspace'],
}

export const landingPage = (view: ConsoleView, menu: ConsoleMenu): string | undefined =>
  LANDING_PAGES[view].find((path) => lists(menu[view], path))

// Pages both views list.
const NODES: MenuEntry = {
  index: '/nodes',
  name: 'Nodes',
  icon: menuIcons.node,
  dataTour: 'menu-nodes',
}
const ALERTS: MenuEntry = { index: '/alerts', name: 'Alerts', icon: menuIcons.fault }
const WORKSPACES: MenuEntry = {
  index: '/workspace',
  name: 'Workspaces',
  icon: menuIcons.queue,
  dataTour: 'menu-workspace',
}
const APPROVALS: MenuEntry = {
  index: '/workspace-access/approvals',
  name: 'Access Approvals',
  elIcon: DocumentChecked,
}
const SECRETS: MenuEntry = {
  index: '/secrets',
  name: 'Secrets',
  icon: menuIcons.secrets,
  dataTour: 'menu-secrets',
}

const visible = (items: MenuEntry[]): MenuEntry[] =>
  items.flatMap((item) => {
    if (item.canAccess === false) return []
    if (!item.children) return [item]
    const children = visible(item.children)
    return children.length ? [{ ...item, children }] : []
  })

const section = (index: string, title: string | undefined, items: MenuEntry[]): MenuSection[] => {
  const shown = visible(items)
  return shown.length ? [{ index, title, items: shown }] : []
}

// Post Training takes the place of Post Train where it is on; the /posttrain pages stay reachable by URL, which
// the lineage of models trained there links to.
function usePostTrainingOn() {
  const userStore = useUserStore()
  const wsStore = useWorkspaceStore()
  const on = ref(false)
  let seq = 0
  watch(
    [() => wsStore.currentWorkspaceId, () => userStore.hasManagerAccess],
    async ([workspace, manager]) => {
      if (!workspace || !manager) return
      const mine = ++seq
      const answer = await postTrainingIsOn(workspace)
      // A slow answer for a workspace left meanwhile is dropped: the latest workspace's answer decides.
      if (mine === seq) on.value = answer
    },
    { immediate: true },
  )
  return on
}

export function useConsoleMenu() {
  const userStore = useUserStore()
  const wsStore = useWorkspaceStore()
  const postTrainingOn = usePostTrainingOn()

  const can = (scope: ScopesKeys) => (wsStore.currentScopes ?? []).includes(scope)
  // Those who decide workspace access requests: managers of any workspace, directly or through a
  // team, and system administrators.
  const managesWorkspaces = computed(
    () => userStore.isManager || (userStore.profile?.managedWorkspaces?.length ?? 0) > 0,
  )

  const userSections = computed<MenuSection[]>(() => {
    const manager = userStore.hasManagerAccess
    return [
      ...section('top', undefined, [
        { index: '/home', name: 'Homepage', elIcon: House },
        {
          index: '/userquickstart',
          name: 'Quick Start',
          icon: menuIcons.quickstart,
          dataTour: 'menu-userquickstart',
        },
        // Open to every user, who look at the nodes before they submit a workload.
        NODES,
        // Members see the alerts of their own workspaces.
        ALERTS,
        // A workspace admin works in the User view and manages the workspace from it.
        { ...WORKSPACES, canAccess: wsStore.isCurrentWorkspaceAdmin() },
        { index: '/workspace-access', name: 'Access Requests', elIcon: Tickets },
        { ...APPROVALS, canAccess: managesWorkspaces.value },
      ]),
      ...section('workloads', 'Workloads', [
        {
          index: 'workloads-infer',
          name: 'Infer',
          icon: menuIcons.infer,
          children: [
            {
              index: '/infer',
              name: 'Deployment',
              canAccess: can('Infer'),
              tooltip: 'Deployment has been disabled by the administrator.',
              icon: menuIcons.deployment,
            },
            {
              index: '/infera',
              name: 'Infera',
              canAccess: can('Infer'),
              tooltip: 'Infera has been disabled by the administrator.',
              icon: menuIcons.infera,
            },
            {
              index: '/atom',
              name: 'Atom',
              canAccess: can('Infer'),
              tooltip: 'Atom has been disabled by the administrator.',
              icon: menuIcons.deployment,
            },
            {
              index: '/sglang-router',
              name: 'SGLangRouter',
              canAccess: can('Infer'),
              tooltip: 'SGLangRouter has been disabled by the administrator.',
              icon: menuIcons.deployment,
            },
          ],
        },
        {
          index: 'workloads-training',
          name: 'Training',
          icon: menuIcons.training,
          children: [
            {
              index: '/training',
              name: 'PyTorch',
              canAccess: can('Train'),
              tooltip: 'PyTorch has been disabled by the administrator.',
              icon: menuIcons.pytorch,
              dataTour: 'menu-training',
            },
            {
              index: '/torchft',
              name: 'TorchFT',
              canAccess: can('Train'),
              tooltip: 'TorchFT has been disabled by the administrator.',
              icon: menuIcons.torchft,
            },
            {
              index: '/rayjob',
              name: 'RayJob',
              canAccess: can('Ray'),
              tooltip: 'RayJob has been disabled by the administrator.',
              icon: menuIcons.rayjob,
            },
            {
              index: '/monarch',
              name: 'Monarch',
              canAccess: can('Train'),
              tooltip: 'Monarch has been disabled by the administrator.',
              icon: menuIcons.monarch,
            },
          ],
        },
        {
          index: '/authoring',
          name: 'Authoring',
          canAccess: can('Authoring'),
          tooltip: 'Authoring has been disabled by the administrator.',
          icon: menuIcons.authoring,
          dataTour: 'menu-authoring',
        },
        {
          index: '/sandbox-workload',
          name: 'Sandbox',
          canAccess: can('Sandbox'),
          tooltip: 'Sandbox has been disabled by the administrator.',
          icon: menuIcons.sandbox,
        },
        {
          index: '/cicd',
          name: 'CICD',
          canAccess: can('CICD'),
          tooltip: 'CICD has been disabled by the administrator.',
          icon: menuIcons.cicd,
        },
      ]),
      ...section('artifacts', 'Artifacts', [
        { index: '/preflight/ws', name: 'Bench', icon: menuIcons.preflight },
        { index: '/download', name: 'Datasync', icon: menuIcons.download },
        { index: '/images', name: 'Images', icon: menuIcons.images, dataTour: 'menu-images' },
        SECRETS,
        { index: '/manageapikeys', name: 'API Keys', icon: menuIcons.apikey },
        { index: '/litellm-gateway', name: 'LLM Gateway', icon: menuIcons.llmGateway },
      ]),
      ...section(
        'model-lab',
        'Model Lab',
        manager
          ? [
              { index: '/model-square', name: 'Model Square', icon: menuIcons.modelSquare },
              postTrainingOn.value
                ? { index: '/post-training', name: 'Post Training', icon: menuIcons.postTraining }
                : { index: '/posttrain', name: 'Post Train', icon: menuIcons.training },
              { index: '/dataset', name: 'Dataset', icon: menuIcons.dataset },
              { index: '/evaluation', name: 'Evaluation', icon: menuIcons.evaluation },
              {
                index: '/model-optimization',
                name: 'Optimization',
                icon: menuIcons.modelOptimization,
              },
            ]
          : [],
      ),
    ]
  })

  const adminSections = computed<MenuSection[]>(() => {
    const manager = userStore.hasManagerAccess
    const workspaceAdmin = manager || wsStore.isCurrentWorkspaceAdmin()
    return [
      ...section('platform', 'Platform', [
        {
          index: '/clusters',
          name: 'Clusters',
          icon: menuIcons.cluster,
          dataTour: 'menu-clusters',
          canAccess: manager,
        },
        NODES,
        {
          index: '/nodeflavor',
          name: 'Flavors',
          icon: menuIcons.flavors,
          dataTour: 'menu-nodeflavors',
          canAccess: manager,
        },
        { index: '/storage', name: 'Storage', elIcon: Coin, canAccess: manager },
        { index: '/registries', name: 'Registries', icon: menuIcons.registry, canAccess: manager },
        // The node SSH and registry credentials of platform setup; the admin Quick Start tour points at it.
        { ...SECRETS, canAccess: manager },
      ]),
      ...section('tenancy', 'Tenancy', [
        { ...WORKSPACES, canAccess: workspaceAdmin },
        { index: '/policy', name: 'Policy', icon: menuIcons.flavors, canAccess: workspaceAdmin },
        // Which users the page lists is decided by the server.
        {
          index: '/usermanage',
          name: 'Users',
          icon: menuIcons.usermanage,
          canAccess: workspaceAdmin,
        },
        { ...APPROVALS, canAccess: managesWorkspaces.value },
      ]),
      ...section('operations', 'Operations', [
        {
          index: '/workload-manage',
          name: 'Workloads',
          icon: menuIcons.training,
          canAccess: manager,
        },
        { index: '/fault', name: 'Faults', icon: menuIcons.fault, canAccess: manager },
        ALERTS,
        { index: '/preflight', name: 'Bench', icon: menuIcons.diagnoser, canAccess: manager },
        { index: '/usage', name: 'Usage', icon: menuIcons.cluster, canAccess: manager },
        { index: '/auditlogs', name: 'Audit Logs', icon: menuIcons.fault, canAccess: manager },
      ]),
      ...section('platform-services', 'Platform Services', [
        { index: '/addons', name: 'Addons', icon: menuIcons.addons, canAccess: manager },
        {
          index: '/addon-suites',
          name: 'Addon Suites',
          icon: menuIcons.addons,
          canAccess: manager,
        },
        {
          index: '/addontemplate',
          name: 'Catalog',
          icon: menuIcons.addon,
          canAccess: manager,
          children: [
            { index: '/addontemplate?type=helm', name: 'Helm' },
            { index: '/addontemplate?type=default', name: 'Node' },
          ],
        },
        { index: '/deploy', name: 'Deploy', icon: menuIcons.deploy, canAccess: manager },
        {
          index: '/quickstart',
          name: 'Quick Start',
          icon: menuIcons.quickstart,
          canAccess: manager,
        },
      ]),
    ]
  })

  const menu = computed<ConsoleMenu>(() => ({
    user: userSections.value,
    admin: adminSections.value,
  }))

  // Someone whose Admin pages are all in their User view too, such as a member, or the manager of
  // another workspace who only decides its access requests, has no switch.
  const hasAdminView = computed(() => {
    const userPages = new Set(pagesOf(menu.value.user))
    return pagesOf(menu.value.admin).some((path) => !userPages.has(path))
  })

  return { hasAdminView, menu }
}

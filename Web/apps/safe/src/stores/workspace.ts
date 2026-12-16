import { defineStore } from 'pinia'
import { getWorkspace } from '@/services/base'
import type { WorkspaceItem } from '@/services'
import type { ScopesKeys } from '@/services/base/type'
import { useUserStore } from './user'
import { useClusterStore } from './cluster'

export interface WorkspaceState {
  totalCount: number
  items: WorkspaceItem[]
  isFetched: boolean
  currentWorkspaceId?: string
}

export const useWorkspaceStore = defineStore('workspace', {
  state: (): WorkspaceState => ({
    totalCount: 0,
    items: [],
    isFetched: false,
    currentWorkspaceId: undefined,
  }),

  // Only the selection is saved: the list is asked for on every page load, so that a workspace
  // the user was given since the last visit shows.
  persist: {
    key: 'workspace',
    storage: localStorage,
    pick: ['currentWorkspaceId'],
  },

  actions: {
    async fetchWorkspace(force = false) {
      try {
        if (this.isFetched && !force) {
          // Already fetched on this page load: keep the cluster in step with the workspace
          this.updateClusterFromWorkspace()
          return
        }

        const res = await getWorkspace()

        this.items = res.items || []

        this.totalCount = res.totalCount
        this.isFetched = true

        const exists = this.items.some((i) => i.workspaceId === this.currentWorkspaceId)
        if (!exists) {
          this.currentWorkspaceId = this.firstWorkspace || undefined
        }

        // Automatically update cluster ID
        this.updateClusterFromWorkspace()
      } catch (err) {
        throw err
      }
    },
    async setCurrentWorkspace(id: string) {
      this.currentWorkspaceId = id
      // Automatically update cluster when switching workspace
      this.updateClusterFromWorkspace()
      // Force refresh workspace data when switching to ensure permission info is up-to-date
      await this.fetchWorkspace(true)
    },
    // Update cluster ID based on current workspace
    updateClusterFromWorkspace() {
      const currentWs = this.items.find((item) => item.workspaceId === this.currentWorkspaceId)
      if (currentWs?.clusterId) {
        const clusterStore = useClusterStore()
        clusterStore.setCurrentCluster(currentWs.clusterId)
      }
    },
  },

  getters: {
    firstWorkspace(state): string | null {
      return state.items[0]?.workspaceId ?? null
    },
    currentNodeFlavor(state): string | undefined {
      return state.items?.find((item) => item.workspaceId === state.currentWorkspaceId)?.flavorId
    },
    currentScopes(state): ScopesKeys[] | undefined {
      return state.items?.find((item) => item.workspaceId === state.currentWorkspaceId)?.scopes
    },
    isCurrentWorkspaceExternal(state): boolean {
      return (
        state.items?.find((item) => item.workspaceId === state.currentWorkspaceId)?.external === true
      )
    },
    totalNodeNum(state): number | undefined {
      return state.items?.find((item) => item.workspaceId === state.currentWorkspaceId)
        ?.currentNodeCount
    },
    isCurrentWorkspaceAdmin: (s) => {
      return (): boolean => {
        const userStore = useUserStore()
        const currentId = s.currentWorkspaceId
        if (!currentId) return false

        const managed = userStore.profile?.managedWorkspaces ?? []
        if (!Array.isArray(managed) || managed.length === 0) return false

        return managed.some((w) => w.id === currentId)
      }
    },
    // Whether the user is an important user of the current workspace
    isCurrentWorkspaceImportant: (s) => {
      return (): boolean => {
        const currentId = s.currentWorkspaceId
        if (!currentId) return false
        return useUserStore().profile?.importantWorkspaces?.includes(currentId) ?? false
      }
    },
    // Whether the user may give a workload high priority in the current workspace
    canUseHighPriority(): () => boolean {
      return () =>
        useUserStore().isManager ||
        this.isCurrentWorkspaceAdmin() ||
        this.isCurrentWorkspaceImportant()
    },
  },
})

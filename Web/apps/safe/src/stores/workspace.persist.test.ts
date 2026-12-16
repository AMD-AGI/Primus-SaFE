import { createApp } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import piniaPersist from 'pinia-plugin-persistedstate'
import { beforeEach, describe, expect, it, vi } from 'vitest'

// Installs the real persistence plugin, as main.ts does, and plays a first visit and a reload
// against one shared storage (see user.persist.test.ts).
vi.hoisted(() => {
  const storage = new Map<string, string>()
  globalThis.localStorage = {
    getItem: (key: string) => storage.get(key) ?? null,
    setItem: (key: string, value: string) => storage.set(key, value),
    removeItem: (key: string) => storage.delete(key),
    clear: () => storage.clear(),
    key: (index: number) => Array.from(storage.keys())[index] ?? null,
    get length() {
      return storage.size
    },
  } as Storage
})

const getWorkspace = vi.fn()

vi.mock('element-plus', () => ({ ElMessage: () => {}, ElMessageBox: {} }))
vi.mock('@/services/login', () => ({
  login: vi.fn(),
  logout: vi.fn(),
  getEnvs: vi.fn(),
  getUserData: vi.fn(),
  getSelfData: vi.fn(),
  getSelfWorkspaces: vi.fn(),
}))
vi.mock('@/services/base', () => ({
  getWorkspace: (...a: unknown[]) => getWorkspace(...a),
  getClusters: vi.fn(),
}))

import { useWorkspaceStore } from './workspace'

const list = (...ids: string[]) => ({
  items: ids.map((id) => ({ workspaceId: id, workspaceName: id, clusterId: 'c-1' })),
  totalCount: ids.length,
})

// Writes to storage happen after the state change that causes them.
const flush = () => new Promise((r) => setTimeout(r, 0))

// One page load: a fresh pinia with the plugin, which restores what the last load saved.
const loadPage = () => {
  const pinia = createPinia()
  pinia.use(piniaPersist)
  createApp({}).use(pinia)
  setActivePinia(pinia)
  return useWorkspaceStore(pinia)
}

describe('what the workspace store saves, and what a reload does with it', () => {
  beforeEach(() => {
    localStorage.clear()
    getWorkspace.mockReset()
  })

  it('saves the selected workspace and nothing else', async () => {
    getWorkspace.mockResolvedValue(list('ws-a', 'ws-b'))
    const store = loadPage()
    await store.fetchWorkspace()
    await store.setCurrentWorkspace('ws-b')
    await flush()

    expect(JSON.parse(localStorage.getItem('workspace') ?? '{}')).toEqual({
      currentWorkspaceId: 'ws-b',
    })
    expect(loadPage().currentWorkspaceId).toBe('ws-b')
  })

  it('asks for the list again after a reload, so a workspace given since then shows', async () => {
    // First visit: the user has no workspace yet.
    getWorkspace.mockResolvedValue(list())
    await loadPage().fetchWorkspace()
    await flush()

    // Access is given meanwhile; the page is loaded again.
    getWorkspace.mockResolvedValue(list('ws-a'))
    const reloaded = loadPage()
    await reloaded.fetchWorkspace()

    expect(reloaded.items.map((i) => i.workspaceId)).toEqual(['ws-a'])
    expect(reloaded.currentWorkspaceId).toBe('ws-a')
  })
})

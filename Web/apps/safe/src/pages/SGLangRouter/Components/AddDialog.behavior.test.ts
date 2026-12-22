// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import { DOMWrapper, enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElMessage } from 'element-plus'
import { DOCKER_IN_POD_NEEDS_GRANT, dockerInPodTurnedOff } from '@/utils/dockerInPod'

const api = vi.hoisted(() => ({
  addWorkload: vi.fn(),
  editWorkload: vi.fn(),
  getWorkloadDetail: vi.fn(),
  resumeWorkload: vi.fn(),
}))
vi.mock('@/services/workload/index', () => api)
vi.mock('@/services', () => ({ getImagesList: vi.fn().mockResolvedValue({ items: [] }) }))

// The signed-in user: a system admin unless a test says otherwise.
const userState = reactive({
  isManager: true,
  profile: { managedWorkspaces: [] as { id: string }[], importantWorkspaces: [] as string[] },
})
vi.mock('@/stores/user', () => ({ useUserStore: () => userState }))

// One workspace on the cluster's nodes, where Docker in Pod needs the workload/privileged grant.
const workspaceState = reactive({
  currentWorkspaceId: 'native',
  items: [{ workspaceId: 'native', external: false }],
})
vi.mock('@/stores/workspace', () => ({ useWorkspaceStore: () => workspaceState }))

import AddDialog from './AddDialog.vue'
import { SGLANG_ROUTER_ROLES, type SGLangRouterFormModel } from '../sglangRouterPayload'

const warning = vi.spyOn(ElMessage, 'warning').mockImplementation(() => undefined as never)
vi.spyOn(ElMessage, 'success').mockImplementation(() => undefined as never)

enableAutoUnmount(afterEach)

// An SGLangRouter workload as the API returns it.
const detail = (overrides: Record<string, unknown> = {}) => ({
  workloadId: 'router-1',
  displayName: 'router',
  description: '',
  priority: 1,
  groupVersionKind: { kind: 'SGLangRouter', version: 'v1' },
  images: ['img', 'img', 'img'],
  entryPoints: ['cm91dGVy', 'cHJlZmlsbA==', 'ZGVjb2Rl'],
  resources: [1, 2, 3].map(() => ({
    replica: 1,
    cpu: '2',
    memory: '4Gi',
    ephemeralStorage: '20Gi',
  })),
  service: {
    name: 'router-svc',
    protocol: 'TCP',
    port: 8000,
    targetPort: 8000,
    serviceType: 'ClusterIP',
  },
  ...overrides,
})

// Opens the dialog for an action, on the workload the API returns when there is one.
const open = async (action: string, source?: Record<string, unknown>) => {
  if (source) api.getWorkloadDetail.mockResolvedValue(source)
  const wrapper = mount(AddDialog, {
    props: { visible: false, action, wlid: source ? 'router-1' : undefined },
    global: { plugins: [ElementPlus] },
  })
  await wrapper.setProps({ visible: true })
  await flushPromises()
  // The drawer renders into the document body.
  const drawer = new DOMWrapper(document.body)
  const field = () => drawer.find('[data-testid="docker-in-pod-field"]')
  return {
    field,
    // Fills what a new workload needs to pass validation.
    fill: async () => {
      const form = (wrapper.vm as unknown as { form: SGLangRouterFormModel }).form
      form.displayName = 'router'
      for (const role of SGLANG_ROUTER_ROLES) form.roles[role].image = 'img'
      await flushPromises()
    },
    toggle: async () => {
      await field().find('.el-switch').trigger('click')
      await flushPromises()
    },
    submit: async () => {
      await drawer
        .findAll('button')
        .find((b) => b.text() === 'Confirm')!
        .trigger('click')
      await flushPromises()
    },
  }
}

describe('SGLangRouter AddDialog Docker in Pod', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    userState.isManager = true
    for (const call of [api.addWorkload, api.editWorkload, api.resumeWorkload]) {
      call.mockResolvedValue({})
    }
  })

  it('creates a workload with the switch off by default', async () => {
    const dialog = await open('Create')
    await dialog.fill()
    await dialog.submit()
    expect(api.addWorkload).toHaveBeenCalledTimes(1)
    expect(api.addWorkload.mock.calls[0][0]).toMatchObject({
      workspace: 'native',
      dockerInPod: false,
    })
  })

  it('creates a workload with the switch the user turned on', async () => {
    const dialog = await open('Create')
    await dialog.fill()
    await dialog.toggle()
    await dialog.submit()
    expect(api.addWorkload).toHaveBeenCalledTimes(1)
    expect(api.addWorkload.mock.calls[0][0]).toMatchObject({
      workspace: 'native',
      dockerInPod: true,
    })
  })

  it.each([true, false])('clones a workload that carries %s with the same value', async (value) => {
    const dialog = await open('Clone', detail({ dockerInPod: value }))
    await dialog.submit()
    expect(api.addWorkload).toHaveBeenCalledTimes(1)
    expect(api.addWorkload.mock.calls[0][0].dockerInPod).toBe(value)
  })

  it('turns a cloned value off with a warning for a user who may not submit it', async () => {
    userState.isManager = false
    const dialog = await open('Clone', detail({ dockerInPod: true }))
    expect(warning.mock.calls).toEqual([[dockerInPodTurnedOff(DOCKER_IN_POD_NEEDS_GRANT)]])
    await dialog.submit()
    expect(api.addWorkload.mock.calls[0][0].dockerInPod).toBe(false)
  })

  it.each([true, false])(
    'resumes a workload that carries %s with the same value',
    async (value) => {
      const dialog = await open('Resume', detail({ dockerInPod: value }))
      await dialog.submit()
      expect(api.resumeWorkload).toHaveBeenCalledTimes(1)
      expect(api.resumeWorkload.mock.calls[0][0]).toBe('router-1')
      expect(api.resumeWorkload.mock.calls[0][1].dockerInPod).toBe(value)
    },
  )

  it('keeps a resumed value on for a user who may not submit it', async () => {
    userState.isManager = false
    const dialog = await open('Resume', detail({ dockerInPod: true }))
    expect(warning).not.toHaveBeenCalled()
    expect(dialog.field().find('.el-switch').classes()).not.toContain('is-disabled')
    await dialog.submit()
    expect(api.resumeWorkload.mock.calls[0][1].dockerInPod).toBe(true)
  })

  it('hides the switch on Edit and leaves the value out of the request', async () => {
    const dialog = await open('Edit', detail({ dockerInPod: true }))
    expect(dialog.field().exists()).toBe(false)
    await dialog.submit()
    expect(api.editWorkload).toHaveBeenCalledTimes(1)
    expect(api.editWorkload.mock.calls[0][0]).toBe('router-1')
    expect(api.editWorkload.mock.calls[0][1]).not.toHaveProperty('dockerInPod')
  })
})

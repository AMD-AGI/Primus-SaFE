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
vi.mock('@/services/workload', () => api)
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
  canUseHighPriority: () => true,
})
vi.mock('@/stores/workspace', () => ({ useWorkspaceStore: () => workspaceState }))

import AddDialog from './AddDialog.vue'
import InferaAddDialog from '@/pages/Infera/Components/AddDialog.vue'

const warning = vi.spyOn(ElMessage, 'warning').mockImplementation(() => undefined as never)
vi.spyOn(ElMessage, 'success').mockImplementation(() => undefined as never)
vi.spyOn(ElMessage, 'error').mockImplementation(() => undefined as never)

enableAutoUnmount(afterEach)

// The Dynamo page mounts the dialog itself; the Infera page mounts it through its own wrapper.
const pages = [
  { name: 'Dynamo', component: AddDialog, kind: 'DynamoDeployment', label: 'dynamo' },
  { name: 'Infera', component: InferaAddDialog, kind: 'InferaDeployment', label: 'infera' },
] as const

describe.each(pages)('$name AddDialog Docker in Pod', ({ component, kind, label }) => {
  // A workload of the page's kind as the API returns it.
  const detail = (overrides: Record<string, unknown> = {}) => ({
    workloadId: `${label}-1`,
    displayName: label,
    priority: 1,
    groupVersionKind: { kind, version: 'v1' },
    images: ['img', 'img'],
    ...overrides,
  })

  // Opens the dialog for an action, on the workload the API returns when there is one.
  const open = async (action: string, source?: Record<string, unknown>) => {
    if (source) api.getWorkloadDetail.mockResolvedValue(source)
    const wrapper = mount(component, {
      props: { visible: false, action, wlid: source ? `${label}-1` : undefined },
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
        await drawer.find('.el-form-item input').setValue(label)
        await flushPromises()
      },
      toggle: async () => {
        await field().find('.el-switch').trigger('click')
        await flushPromises()
      },
      submit: async () => {
        await drawer.find('.drawer-footer .el-button--primary').trigger('click')
        await flushPromises()
      },
    }
  }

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
      workspaceId: 'native',
      displayName: label,
      groupVersionKind: { kind },
      dockerInPod: false,
    })
  })

  it('creates a workload with the switch the user turned on', async () => {
    const dialog = await open('Create')
    await dialog.fill()
    await dialog.toggle()
    await dialog.submit()
    expect(api.addWorkload).toHaveBeenCalledTimes(1)
    expect(api.addWorkload.mock.calls[0][0].dockerInPod).toBe(true)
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
      expect(api.resumeWorkload.mock.calls[0][0]).toBe(`${label}-1`)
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
    expect(api.editWorkload.mock.calls[0][0]).toBe(`${label}-1`)
    expect(api.editWorkload.mock.calls[0][1]).not.toHaveProperty('dockerInPod')
  })
})

// @vitest-environment jsdom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus from 'element-plus'
import { DOCKER_IN_POD_HINT, DOCKER_IN_POD_NEEDS_GRANT } from '@/utils/dockerInPod'

// The signed-in user: a plain member unless a test says otherwise.
const userState = reactive({
  isManager: false,
  profile: { managedWorkspaces: [] as { id: string }[], importantWorkspaces: [] as string[] },
})
vi.mock('@/stores/user', () => ({ useUserStore: () => userState }))

// Two workspaces: native runs on the cluster's nodes, external on external capacity.
const workspaceState = reactive({
  currentWorkspaceId: 'native',
  items: [
    { workspaceId: 'native', external: false },
    { workspaceId: 'external', external: true },
  ],
})
vi.mock('@/stores/workspace', () => ({ useWorkspaceStore: () => workspaceState }))

import DockerInPodField from './DockerInPodField.vue'

// Mounts the field and returns the wrapper with what it shows and the values it emitted.
const mountField = async (props: Record<string, unknown>) => {
  const wrapper = mount(DockerInPodField, { props, global: { plugins: [ElementPlus] } })
  await flushPromises()
  return {
    wrapper,
    disabled: () => wrapper.find('.el-switch').classes().includes('is-disabled'),
    hint: () => wrapper.find('.el-text').text(),
    emitted: () => (wrapper.emitted('update:modelValue') ?? []).map((e) => e[0]),
  }
}

describe('DockerInPodField', () => {
  beforeEach(() => {
    userState.isManager = false
    userState.profile.managedWorkspaces = []
    userState.profile.importantWorkspaces = []
    workspaceState.currentWorkspaceId = 'native'
  })

  it('is refused with the reason for a plain member of a workspace on cluster nodes', async () => {
    const f = await mountField({ modelValue: false })
    expect(f.disabled()).toBe(true)
    expect(f.hint()).toBe(DOCKER_IN_POD_NEEDS_GRANT)
    expect(f.emitted()).toEqual([])
  })

  it('turns off a value carried over that the user may not submit', async () => {
    const f = await mountField({ modelValue: true })
    expect(f.emitted()).toEqual([false])
  })

  it.each([
    ['an important user', () => userState.profile.importantWorkspaces.push('native')],
    ['a workspace admin', () => userState.profile.managedWorkspaces.push({ id: 'native' })],
    ['a system admin', () => (userState.isManager = true)],
  ])('is open to %s', async (_name, grant) => {
    grant()
    const f = await mountField({ modelValue: true })
    expect(f.disabled()).toBe(false)
    expect(f.hint()).toBe(DOCKER_IN_POD_HINT)
    expect(f.emitted()).toEqual([])
  })

  it('is open to everyone in a workspace on external capacity', async () => {
    const f = await mountField({ modelValue: true, workspaceId: 'external' })
    expect(f.disabled()).toBe(false)
    expect(f.emitted()).toEqual([])
  })

  it('follows the workspace the workload is cloned into', async () => {
    const f = await mountField({ modelValue: true, workspaceId: 'external' })
    await f.wrapper.setProps({ workspaceId: 'native' })
    await flushPromises()
    expect(f.disabled()).toBe(true)
    expect(f.emitted()).toEqual([false])
  })

  it('is open to everyone for a CI/CD kind and stays on', async () => {
    const f = await mountField({ modelValue: true, cicd: true })
    expect(f.disabled()).toBe(false)
    expect(f.emitted()).toEqual([])
  })

  it('emits the value the user switches to', async () => {
    const f = await mountField({ modelValue: false, workspaceId: 'external' })
    await f.wrapper.find('.el-switch').trigger('click')
    expect(f.emitted()).toEqual([true])
  })
})

// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElMessage } from 'element-plus'
import {
  DOCKER_IN_POD_HINT,
  DOCKER_IN_POD_NEEDS_GRANT,
  dockerInPodTurnedOff,
} from '@/utils/dockerInPod'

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

// The warnings the field raised, newest last.
const warning = vi.spyOn(ElMessage, 'warning').mockImplementation(() => undefined as never)
const warnings = () => warning.mock.calls.map((call) => call[0])
const TURNED_OFF = dockerInPodTurnedOff(DOCKER_IN_POD_NEEDS_GRANT)

// A field lives for one test only.
enableAutoUnmount(afterEach)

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
    warning.mockClear()
  })

  it('is refused with the reason for a plain member of a workspace on cluster nodes', async () => {
    const f = await mountField({ modelValue: false })
    expect(f.disabled()).toBe(true)
    expect(f.hint()).toBe(DOCKER_IN_POD_NEEDS_GRANT)
    expect(f.emitted()).toEqual([])
    expect(warnings()).toEqual([])
  })

  it('turns off a value carried over that the user may not submit and says why', async () => {
    const f = await mountField({ modelValue: false })
    await f.wrapper.setProps({ modelValue: true })
    await flushPromises()
    expect(f.emitted()).toEqual([false])
    expect(f.disabled()).toBe(true)
    expect(warnings()).toEqual([TURNED_OFF])
  })

  it('turns off the value it is mounted with, without a warning', async () => {
    const f = await mountField({ modelValue: true })
    expect(f.emitted()).toEqual([false])
    expect(warnings()).toEqual([])
  })

  it('warns once for each value it turns off, not when it renders again', async () => {
    const f = await mountField({ modelValue: false })
    await f.wrapper.setProps({ modelValue: true })
    await f.wrapper.setProps({ modelValue: false })
    await f.wrapper.setProps({ disabled: true })
    await f.wrapper.setProps({ disabled: false })
    f.wrapper.vm.$forceUpdate()
    await flushPromises()
    expect(warnings()).toEqual([TURNED_OFF])

    await f.wrapper.setProps({ modelValue: true })
    await flushPromises()
    expect(f.emitted()).toEqual([false, false])
    expect(warnings()).toEqual([TURNED_OFF, TURNED_OFF])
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
    expect(warnings()).toEqual([])
  })

  it('is open to everyone in a workspace on external capacity', async () => {
    const f = await mountField({ modelValue: true, workspaceId: 'external' })
    expect(f.disabled()).toBe(false)
    expect(f.emitted()).toEqual([])
  })

  it('follows the workspace the workload is cloned into', async () => {
    const f = await mountField({ modelValue: true, workspaceId: 'external' })
    expect(warnings()).toEqual([])
    await f.wrapper.setProps({ workspaceId: 'native' })
    await flushPromises()
    expect(f.disabled()).toBe(true)
    expect(f.emitted()).toEqual([false])
    expect(warnings()).toEqual([TURNED_OFF])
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

  describe('with keep, for a workload that is resumed', () => {
    it('leaves a value the user may not submit on, with the reason and no warning', async () => {
      const f = await mountField({ modelValue: true, keep: true })
      expect(f.emitted()).toEqual([])
      expect(f.disabled()).toBe(false)
      expect(f.hint()).toBe(DOCKER_IN_POD_NEEDS_GRANT)
      expect(warnings()).toEqual([])
    })

    it('lets the user turn the value off and then refuses to turn it on again', async () => {
      const f = await mountField({ modelValue: true, keep: true })
      await f.wrapper.find('.el-switch').trigger('click')
      expect(f.emitted()).toEqual([false])
      expect(f.disabled()).toBe(true)
      expect(warnings()).toEqual([])
    })

    it('refuses a value that is off like any other form', async () => {
      const f = await mountField({ modelValue: false, keep: true })
      expect(f.disabled()).toBe(true)
      expect(f.hint()).toBe(DOCKER_IN_POD_NEEDS_GRANT)
      expect(f.emitted()).toEqual([])
    })

    it('keeps the value on when the target workspace changes', async () => {
      const f = await mountField({ modelValue: true, keep: true, workspaceId: 'external' })
      await f.wrapper.setProps({ workspaceId: 'native' })
      await flushPromises()
      expect(f.emitted()).toEqual([])
      expect(f.disabled()).toBe(false)
      expect(warnings()).toEqual([])
    })

    it('turns the value off with the warning once the form stops keeping it', async () => {
      const f = await mountField({ modelValue: true, keep: true })
      await f.wrapper.setProps({ keep: false })
      await flushPromises()
      expect(f.emitted()).toEqual([false])
      expect(warnings()).toEqual([TURNED_OFF])
    })
  })
})

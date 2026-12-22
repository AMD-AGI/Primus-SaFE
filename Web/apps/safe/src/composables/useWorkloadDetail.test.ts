import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ElMessage, ElMessageBox } from 'element-plus'

const services = vi.hoisted(() => ({
  getWorkloadDetail: vi.fn(),
  addWorkload: vi.fn(),
  deleteWorkload: vi.fn(),
  stopWorkload: vi.fn(),
}))
vi.mock('@/services', () => services)
vi.mock('vue-router', () => ({
  useRoute: () => ({ query: { id: 'wl-1' } }),
  useRouter: () => ({ push: vi.fn() }),
}))
vi.mock('@/stores/workspace', () => ({
  useWorkspaceStore: () => ({ currentWorkspaceId: 'workspace-a' }),
}))
vi.mock('@/composables/useWorkloadResumePermission', () => ({
  ensureResumeCooldownElapsed: () => true,
}))

import { useWorkloadDetail } from './useWorkloadDetail'

// Resumes a workload with the given detail from its detail page and returns the request body.
const resume = async (detail: Record<string, unknown>) => {
  services.getWorkloadDetail.mockResolvedValue({
    workloadId: 'wl-1',
    displayName: 'wl',
    resources: [{ replica: 1, cpu: '1', memory: '1Gi' }],
    ...detail,
  })
  const { onResume } = useWorkloadDetail({ redirectPath: '/' })
  await onResume()
  expect(services.addWorkload).toHaveBeenCalledTimes(1)
  return services.addWorkload.mock.calls[0][0] as { dockerInPod?: boolean }
}

// The part of a workload detail that names its kind.
const gvk = (kind: string) => ({ groupVersionKind: { kind, version: 'v1' } })

describe('useWorkloadDetail onResume', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    services.addWorkload.mockResolvedValue({})
    vi.spyOn(ElMessageBox, 'confirm').mockResolvedValue('confirm' as never)
    vi.spyOn(ElMessage, 'success').mockImplementation(() => undefined as never)
    vi.spyOn(ElMessage, 'error').mockImplementation(() => undefined as never)
  })

  const kinds = [
    'AutoscalingRunnerSet',
    'VLLMServer',
    'Atom',
    'SGLangRouter',
    'Deployment',
    'PyTorchJob',
  ]

  it.each(kinds.flatMap((kind) => [true, false].map((value) => [kind, value] as const)))(
    'sends the dockerInPod of a %s that carries %s',
    async (kind, value) => {
      const body = await resume({ ...gvk(kind), dockerInPod: value })
      expect(body.dockerInPod).toBe(value)
    },
  )

  it.each([
    ['AutoscalingRunnerSet', true],
    ['EphemeralRunner', true],
    ['UnifiedJob', true],
    ['GithubRunner', false],
    ['PyTorchJob', false],
    ['Deployment', false],
  ] as const)('sends the default of the kind for a %s that carries none', async (kind, want) => {
    const body = await resume(gvk(kind))
    expect(body.dockerInPod).toBe(want)
  })
})

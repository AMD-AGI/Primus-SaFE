import { describe, expect, it } from 'vitest'
import { decodeFromBase64String } from '@/utils'
import {
  buildInferaCreatePayload,
  createDefaultInferaForm,
} from './inferaPayload'

describe('inferaPayload', () => {
  it('uses the Infera defaults image by default', () => {
    const form = createDefaultInferaForm()

    expect(form.image).toBe(
      'harbor.core42.primus-safe.amd.com/primussafe/infera-engine-sglang:0.1.0-rocm-20260610',
    )
  })

  it('uses kv-aware as the default router policy and allows round-robin', () => {
    const form = createDefaultInferaForm()
    expect(form.routerPolicy).toBe('kv-aware')

    form.routerPolicy = 'round-robin'
    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    const frontendEntrypoint = decodeFromBase64String(payload.entryPoints[0])
    expect(frontendEntrypoint).toBe(
      'python3 -m infera.server --host 0.0.0.0 --port 8000 --router-policy round-robin --router-tokenizer-path /wekafs/models/DeepSeek-R1-0528',
    )
    expect(frontendEntrypoint).not.toContain('--discovery-backend')
    expect(frontendEntrypoint).not.toContain('--request-transport')
  })

  it('builds a single-node Infera payload with the standard worker entrypoint', () => {
    const form = createDefaultInferaForm()
    form.displayName = 'infera-ds-r1-single'

    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    expect(payload.images).toEqual([form.image, form.image])
    expect(payload.resources).toEqual([
      { replica: 1, cpu: '4', memory: '16Gi' },
      {
        replica: 1,
        cpu: '64',
        gpu: '8',
        memory: '256Gi',
        sharedMemory: '200Gi',
      },
    ])
    expect(payload.inferaOptions).toEqual({
      serviceRoles: ['frontend', 'worker'],
    })
    const frontendEntrypoint = decodeFromBase64String(payload.entryPoints[0])
    const workerEntrypoint = decodeFromBase64String(payload.entryPoints[1])
    expect(frontendEntrypoint).toContain('--router-policy kv-aware')
    expect(workerEntrypoint).toContain('--tp-size 8')
    expect(workerEntrypoint).toContain('--ep-size 8')
  })

  it('builds an aggregation Infera payload with frontend and worker roles', () => {
    const form = createDefaultInferaForm()
    form.displayName = 'infera-ds-r1-agg-nats'
    form.enableAggregation = true
    form.worker.replica = 2

    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    expect(payload).toMatchObject({ workspaceId: 'core42-hyperloom' })
    expect(payload.groupVersionKind).toEqual({ kind: 'InferaDeployment', version: 'v1' })
    expect(payload.images).toEqual([form.image, form.image])
    expect(payload.resources).toEqual([
      { replica: 1, cpu: '4', memory: '16Gi' },
      {
        replica: 2,
        cpu: '64',
        gpu: '8',
        memory: '256Gi',
        sharedMemory: '200Gi',
      },
    ])
    expect(payload.inferaOptions).toEqual({
      serviceRoles: ['frontend', 'worker'],
    })
    expect(payload.env).toEqual({ HF_HOME: '/data/hf-cache', NCCL_DEBUG: 'INFO' })
    expect(payload.service).toEqual({
      protocol: 'TCP',
      port: 8000,
      targetPort: 8000,
      serviceType: 'ClusterIP',
    })
    const workerEntrypoint = decodeFromBase64String(payload.entryPoints[1])
    expect(workerEntrypoint).toContain('python3 -m infera.engine.sglang')
    expect(workerEntrypoint).toContain('--tp-size 16')
    expect(workerEntrypoint).toContain('--ep-size 16')
    expect(workerEntrypoint).toContain('--enable-dp-attention')
    expect(workerEntrypoint).not.toContain('--discovery-backend')
    expect(workerEntrypoint).not.toContain('--request-transport')
    expect(workerEntrypoint).not.toContain('--kv-event-transport')
    expect(workerEntrypoint).not.toContain('--disaggregation-ib-device')
  })

  it('builds a PD Infera payload with role-specific entrypoints and mori KV backend', () => {
    const form = createDefaultInferaForm()
    form.displayName = 'infera-ds-r1-pd-nats'
    form.enablePd = true
    form.image = 'harbor.core42.primus-safe.amd.com/primussafe/infera-engine-sglang:0.1.0-rocm-v5'
    form.kvTransferBackend = 'mori'
    form.prefillBackendEngine = 'vllm'
    form.decodeBackendEngine = 'sglang'
    form.prefill.tpSize = 8
    form.prefill.epSize = 8
    form.decode.tpSize = 4
    form.decode.epSize = 4

    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    expect(payload.images).toEqual([form.image, form.image, form.image])
    expect(payload.resources).toEqual([
      { replica: 1, cpu: '4', memory: '16Gi' },
      {
        replica: 1,
        cpu: '64',
        gpu: '8',
        memory: '256Gi',
        sharedMemory: '200Gi',
      },
      {
        replica: 1,
        cpu: '64',
        gpu: '8',
        memory: '256Gi',
        sharedMemory: '200Gi',
      },
    ])
    expect(payload.inferaOptions).toEqual({
      serviceRoles: ['frontend', 'prefill', 'decode'],
      kvTransferBackend: 'mori',
    })
    expect(payload.env).toEqual({ HF_HOME: '/data/hf-cache', NCCL_DEBUG: 'INFO' })
    const prefillEntrypoint = decodeFromBase64String(payload.entryPoints[1])
    const decodeEntrypoint = decodeFromBase64String(payload.entryPoints[2])
    expect(prefillEntrypoint).toContain('python3 -m infera.engine.vllm')
    expect(decodeEntrypoint).toContain('python3 -m infera.engine.sglang')
    expect(prefillEntrypoint).toContain('--tp-size 8')
    expect(prefillEntrypoint).toContain('--ep-size 8')
    expect(decodeEntrypoint).toContain('--tp-size 4')
    expect(decodeEntrypoint).toContain('--ep-size 4')
    expect(prefillEntrypoint).not.toBe(decodeEntrypoint)
    expect(prefillEntrypoint).toContain('--enable-dp-attention')
    expect(decodeEntrypoint).toContain('--enable-dp-attention')
    expect(prefillEntrypoint).not.toContain('--disaggregation-ib-device')
    expect(decodeEntrypoint).not.toContain('--disaggregation-ib-device')
  })

  it('uses custom Infera role entrypoints independently', () => {
    const form = createDefaultInferaForm()
    form.enablePd = true
    form.prefillEntrypoint = 'python3 -m infera.engine.sglang --model-path /models/prefill\n'
    form.decodeEntrypoint = 'python3 -m infera.engine.sglang --model-path /models/decode\n'

    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    expect(decodeFromBase64String(payload.entryPoints[1])).toBe(form.prefillEntrypoint)
    expect(decodeFromBase64String(payload.entryPoints[2])).toBe(form.decodeEntrypoint)
  })

  it('uses a custom Infera frontend entrypoint when provided', () => {
    const form = createDefaultInferaForm()
    form.frontendEntrypoint = 'python3 -m infera.server --host 0.0.0.0 --port 9000 --router-tokenizer-path /models/custom\n'

    const payload = buildInferaCreatePayload(form, 'core42-hyperloom')

    expect(decodeFromBase64String(payload.entryPoints[0])).toBe(form.frontendEntrypoint)
  })

  it('omits the service name so the backend defaults it to the workload id', () => {
    const form = createDefaultInferaForm()

    expect(form.service.name).toBe('')
    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).not.toHaveProperty('name')
  })

  it('sends a trimmed service name in both single-node and PD mode', () => {
    const form = createDefaultInferaForm()
    form.service.name = '  infera-glm53-1p1d  '

    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).toEqual({
      name: 'infera-glm53-1p1d',
      protocol: 'TCP',
      port: 8000,
      targetPort: 8000,
      serviceType: 'ClusterIP',
    })

    form.enablePd = true
    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).toMatchObject({
      name: 'infera-glm53-1p1d',
    })
  })

  it('points both service ports at the frontend entrypoint port', () => {
    const form = createDefaultInferaForm()

    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).toMatchObject({
      port: 8000,
      targetPort: 8000,
    })

    form.frontendEntrypoint =
      'python3 -m infera.server --host 0.0.0.0 --port 9001 --router-tokenizer-path /models/x'
    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).toMatchObject({
      port: 9001,
      targetPort: 9001,
    })
  })

  it('falls back to the default port when the entrypoint has no usable port', () => {
    const form = createDefaultInferaForm()
    form.frontendEntrypoint = 'python3 -m infera.server --host 0.0.0.0 --router-policy kv-aware'

    expect(buildInferaCreatePayload(form, 'core42-hyperloom').service).toMatchObject({
      port: 8000,
      targetPort: 8000,
    })
  })

  it('starts with dockerInPod off', () => {
    expect(createDefaultInferaForm().dockerInPod).toBe(false)
  })

  it.each([
    ['single-node', false, true],
    ['single-node', false, false],
    ['PD', true, true],
    ['PD', true, false],
  ])('carries dockerInPod in a %s payload (PD %s, value %s)', (_mode, enablePd, dockerInPod) => {
    const form = createDefaultInferaForm()
    form.enablePd = enablePd
    form.dockerInPod = dockerInPod

    expect(buildInferaCreatePayload(form, 'core42-hyperloom').dockerInPod).toBe(dockerInPod)
  })
})

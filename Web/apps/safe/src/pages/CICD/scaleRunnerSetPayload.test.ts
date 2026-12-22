import { describe, expect, it } from 'vitest'
import { encodeToBase64String } from '@/utils'
import {
  buildScaleRunnerSetCreatePayload,
  buildScaleRunnerSetFixedResource,
  buildScaleRunnerSetUserResource,
  type ScaleRunnerSetForm,
} from './scaleRunnerSetPayload'

const baseForm = (overrides: Partial<ScaleRunnerSetForm> = {}): ScaleRunnerSetForm => ({
  displayName: 'unified-runners',
  groupVersionKind: { kind: 'AutoscalingRunnerSet', version: 'v1' },
  description: '',
  entryPoint: 'bash run.sh',
  isSupervised: false,
  image: 'harbor.example/runner:1.0',
  maxRetry: 50,
  priority: 1,
  unifiedJobEnable: false,
  githubConfigUrl: 'https://github.com/AMD-BRAIN-Internal/autopilot',
  githubAuthType: 'github_app',
  githubAppId: '12345',
  githubAppInstallationId: '67890',
  githubAppPrivateKey: 'private-key',
  githubToken: '',
  proxyUrl: '',
  proxyUsername: 'github',
  proxyPassword: '',
  resource: { replica: 1, cpu: '4', gpu: '0', memory: '16', ephemeralStorage: '100' },
  timeout: undefined,
  ttlSecondsAfterFinished: 10,
  excludedNodes: [],
  isTolerateAll: false,
  secretIds: [],
  forceHostNetwork: false,
  dockerInPod: true,
  envList: [{ key: '', value: '' }],
  ...overrides,
})

const options = {
  workspace: 'control-plan-hyperloom',
  githubAuth: {
    type: 'github_app' as const,
    appId: '12345',
    installationId: '67890',
    privateKey: 'private-key',
  },
}

describe('AutoscalingRunnerSet resources', () => {
  it('records the requested resources with half the memory as shared memory', () => {
    expect(buildScaleRunnerSetUserResource(baseForm())).toEqual({
      replica: 1,
      cpu: '4',
      gpu: '0',
      memory: '16Gi',
      sharedMemory: '8Gi',
      ephemeralStorage: '100Gi',
    })
  })

  it('submits fixed resources that grow with unified jobs', () => {
    expect(buildScaleRunnerSetFixedResource(baseForm())).toEqual({
      replica: 1,
      cpu: '1',
      gpu: '0',
      memory: '4Gi',
      ephemeralStorage: '10Gi',
    })
    expect(buildScaleRunnerSetFixedResource(baseForm({ unifiedJobEnable: true }))).toMatchObject({
      cpu: '2',
      memory: '8Gi',
    })
  })
})

describe('AutoscalingRunnerSet create payload', () => {
  it('sends the workload fields, the fixed resources and the form wrapped into env', () => {
    const payload = buildScaleRunnerSetCreatePayload(
      baseForm({ envList: [{ key: 'CUSTOM', value: 'kept' }] }),
      options,
    )

    expect(payload).toMatchObject({
      displayName: 'unified-runners',
      groupVersionKind: { kind: 'AutoscalingRunnerSet', version: 'v1' },
      workspace: 'control-plan-hyperloom',
      priority: 1,
      maxRetry: 50,
      isTolerateAll: false,
      forceHostNetwork: false,
      dockerInPod: true,
      resources: [{ replica: 1, cpu: '1', gpu: '0', memory: '4Gi', ephemeralStorage: '10Gi' }],
      githubAuth: options.githubAuth,
    })
    expect(payload.env).toEqual({
      UNIFIED_JOB_ENABLE: 'false',
      GITHUB_CONFIG_URL: 'https://github.com/AMD-BRAIN-Internal/autopilot',
      RESOURCES: JSON.stringify(buildScaleRunnerSetUserResource(baseForm())),
      IMAGE: 'harbor.example/runner:1.0',
      ENTRYPOINT: encodeToBase64String('bash run.sh'),
      CUSTOM: 'kept',
    })
  })

  it.each([true, false])('carries dockerInPod %s as the form has it', (dockerInPod) => {
    const payload = buildScaleRunnerSetCreatePayload(baseForm({ dockerInPod }), options)

    expect(payload.dockerInPod).toBe(dockerInPod)
  })

  it('keeps the credentials, the image and the form resources off the body', () => {
    const payload = buildScaleRunnerSetCreatePayload(baseForm(), options)

    for (const key of [
      'resource',
      'entryPoint',
      'timeout',
      'unifiedJobEnable',
      'githubConfigUrl',
      'githubAuthType',
      'githubAppId',
      'githubAppInstallationId',
      'githubAppPrivateKey',
      'githubToken',
      'proxyUrl',
      'proxyUsername',
      'proxyPassword',
      'image',
    ]) {
      expect(payload).not.toHaveProperty(key)
    }
  })

  it('includes optional fields only when they carry a value', () => {
    const bare = buildScaleRunnerSetCreatePayload(baseForm(), options)
    expect(bare).not.toHaveProperty('secrets')
    expect(bare).not.toHaveProperty('useWorkspaceStorage')

    const payload = buildScaleRunnerSetCreatePayload(
      baseForm({ excludedNodes: ['node-a', ''], secretIds: ['secret-1'] }),
      { ...options, useWorkspaceStorage: false },
    )
    expect(payload).toMatchObject({
      excludedNodes: ['node-a'],
      secrets: [{ id: 'secret-1' }],
      useWorkspaceStorage: false,
    })
  })
})

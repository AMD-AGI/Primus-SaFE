import type { GitHubAuthPayload } from '@/services/workload/type'
import { convertListToKeyValueMap, encodeToBase64String } from '@/utils'
import type { GitHubAuthForm } from './Components/githubAuth'
import { SCALE_SET_MANAGED_ENV, mergeUserEnv } from './githubRunnerPayload'

export interface ScaleRunnerSetResourceForm {
  replica: number
  cpu: string
  gpu?: string
  memory: string
  ephemeralStorage: string
}

export interface ScaleRunnerSetForm extends GitHubAuthForm {
  displayName: string
  groupVersionKind: { kind: string; version: string }
  description: string
  entryPoint: string
  isSupervised: boolean
  image: string
  maxRetry: number
  priority: number
  unifiedJobEnable: boolean
  githubConfigUrl: string
  proxyUrl: string
  proxyUsername: string
  proxyPassword: string
  resource: ScaleRunnerSetResourceForm
  timeout?: number
  ttlSecondsAfterFinished: number
  excludedNodes: string[]
  isTolerateAll: boolean
  secretIds: string[]
  forceHostNetwork: boolean
  dockerInPod: boolean
  envList: { key: string; value: string }[]
}

// The resources the form asks for. They travel in the RESOURCES env, not as workload resources.
export function buildScaleRunnerSetUserResource(form: Pick<ScaleRunnerSetForm, 'resource'>) {
  return {
    replica: 1,
    cpu: form.resource.cpu,
    gpu: form.resource.gpu || '0',
    memory: `${form.resource.memory}Gi`,
    sharedMemory: `${Math.floor(Number(form.resource.memory) / 2)}Gi`,
    ephemeralStorage: `${form.resource.ephemeralStorage}Gi`,
  }
}

// The fixed resources an AutoscalingRunnerSet is submitted with.
export function buildScaleRunnerSetFixedResource(
  form: Pick<ScaleRunnerSetForm, 'unifiedJobEnable'>,
) {
  return {
    replica: 1,
    cpu: form.unifiedJobEnable ? '2' : '1',
    gpu: '0',
    memory: form.unifiedJobEnable ? '8Gi' : '4Gi',
    ephemeralStorage: '10Gi',
  }
}

// The env of a new AutoscalingRunnerSet: the keys the form owns, with the custom env around them.
export function buildScaleRunnerSetEnv(
  form: Pick<
    ScaleRunnerSetForm,
    'unifiedJobEnable' | 'githubConfigUrl' | 'resource' | 'image' | 'entryPoint' | 'envList'
  >,
): Record<string, string> {
  return mergeUserEnv(
    {
      UNIFIED_JOB_ENABLE: String(form.unifiedJobEnable),
      GITHUB_CONFIG_URL: form.githubConfigUrl,
      RESOURCES: JSON.stringify(buildScaleRunnerSetUserResource(form)),
      IMAGE: form.image,
      ENTRYPOINT: encodeToBase64String(form.entryPoint),
    },
    convertListToKeyValueMap(form.envList),
    SCALE_SET_MANAGED_ENV,
  )
}

// The body that creates or resumes an AutoscalingRunnerSet. Image, entry point and resources go
// into env, the GitHub credentials go into githubAuth, the proxy fields are left out, and every
// other form field goes on the body as it is.
export function buildScaleRunnerSetCreatePayload(
  form: ScaleRunnerSetForm,
  options: {
    workspace: string
    githubAuth: GitHubAuthPayload
    useWorkspaceStorage?: boolean
  },
) {
  const {
    resource: _resource,
    entryPoint: _entryPoint,
    timeout: _timeout,
    unifiedJobEnable: _unifiedJobEnable,
    githubConfigUrl: _githubConfigUrl,
    githubAuthType: _githubAuthType,
    githubAppId: _githubAppId,
    githubAppInstallationId: _githubAppInstallationId,
    githubAppPrivateKey: _githubAppPrivateKey,
    githubToken: _githubToken,
    proxyUrl: _proxyUrl,
    proxyUsername: _proxyUsername,
    proxyPassword: _proxyPassword,
    image: _image,
    ...carried
  } = form
  const excludedNodes = (carried.excludedNodes ?? []).filter(Boolean)
  const secrets = form.secretIds.map((id) => ({ id }))

  return {
    ...carried,
    resources: [buildScaleRunnerSetFixedResource(form)],
    workspace: options.workspace,
    env: buildScaleRunnerSetEnv(form),
    githubAuth: options.githubAuth,
    ...(excludedNodes.length ? { excludedNodes } : {}),
    ...(secrets.length > 0 ? { secrets } : {}),
    ...(options.useWorkspaceStorage !== undefined
      ? { useWorkspaceStorage: options.useWorkspaceStorage }
      : {}),
  }
}

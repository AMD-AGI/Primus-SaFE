import { describe, expect, it } from 'vitest'
import {
  DOCKER_IN_POD_HINT,
  DOCKER_IN_POD_NEEDS_GRANT,
  dockerInPodDefault,
  dockerInPodOf,
  dockerInPodRefusal,
  dockerInPodTurnedOff,
} from './dockerInPod'

describe('dockerInPodRefusal', () => {
  const none = { external: false, cicd: false, privileged: false }

  it.each([
    ['a workspace on external capacity needs no grant', { ...none, external: true }, ''],
    ['a CI/CD kind needs no grant', { ...none, cicd: true }, ''],
    ['a holder of workload/privileged may turn it on', { ...none, privileged: true }, ''],
    ['anyone else is refused', none, DOCKER_IN_POD_NEEDS_GRANT],
  ])('%s', (_name, ctx, want) => {
    expect(dockerInPodRefusal(ctx)).toBe(want)
  })
})

describe('the texts next to the switch', () => {
  it('describes a Docker endpoint that runs containers', () => {
    expect(DOCKER_IN_POD_HINT).toContain('DOCKER_HOST')
    expect(DOCKER_IN_POD_HINT).toContain('run containers')
    expect(DOCKER_IN_POD_HINT).not.toContain('build')
  })

  it('says the value was turned off and why', () => {
    expect(dockerInPodTurnedOff(DOCKER_IN_POD_NEEDS_GRANT)).toBe(
      `Docker in Pod was turned off. ${DOCKER_IN_POD_NEEDS_GRANT}`,
    )
  })
})

describe('dockerInPodDefault', () => {
  it.each(['AutoscalingRunnerSet', 'EphemeralRunner', 'UnifiedJob'])('is on for %s', (kind) => {
    expect(dockerInPodDefault(kind)).toBe(true)
  })

  it.each([
    'GithubRunner',
    'PyTorchJob',
    'Authoring',
    'TorchFT',
    'RayJob',
    'Deployment',
    'StatefulSet',
    'DynamoDeployment',
    'InferaDeployment',
    'Atom',
    'SGLangRouter',
    '',
    undefined,
  ])('is off for %s', (kind) => {
    expect(dockerInPodDefault(kind)).toBe(false)
  })
})

describe('dockerInPodOf', () => {
  const runnerSet = { groupVersionKind: { kind: 'AutoscalingRunnerSet' } }
  const training = { groupVersionKind: { kind: 'PyTorchJob' } }

  it.each([
    ['on', { ...training, dockerInPod: true }, true],
    ['off wins over the default of the kind', { ...runnerSet, dockerInPod: false }, false],
    ['a response without the field takes the default of its kind', runnerSet, true],
    ['a response without the field is off for any other kind', training, false],
    ['a response without a kind is off', {}, false],
    ['no detail is off', null, false],
  ])('%s', (_name, detail, want) => {
    expect(dockerInPodOf(detail)).toBe(want)
  })
})

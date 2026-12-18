import { describe, expect, it } from 'vitest'
import { DOCKER_IN_POD_NEEDS_GRANT, dockerInPodOf, dockerInPodRefusal } from './dockerInPod'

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

describe('dockerInPodOf', () => {
  it.each([
    ['on', { dockerInPod: true }, false, true],
    ['off wins over the fallback', { dockerInPod: false }, true, false],
    ['a response without the field takes the fallback', {}, true, true],
    ['no detail takes the fallback', null, false, false],
  ])('%s', (_name, detail, fallback, want) => {
    expect(dockerInPodOf(detail, fallback)).toBe(want)
  })
})

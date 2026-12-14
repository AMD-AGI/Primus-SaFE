import { describe, expect, it } from 'vitest'
import type { PolicyItem } from '@/services'
import {
  formatSeconds,
  fromPersonalForm,
  kindsLabel,
  listTiers,
  lowUtilSummary,
  tierSummary,
  toPersonalForm,
} from './policyFormat'

const policy = (name: string, over: Partial<PolicyItem>): PolicyItem => ({
  name,
  resourceVersion: '1',
  generation: 1,
  creationTime: '',
  rules: {},
  ...over,
})

describe('listTiers', () => {
  it('lists one tier per policy, sorted by tier order', () => {
    const tiers = listTiers([
      policy('adv', {
        tier: { name: 'Advanced' },
        rules: { maxResources: { gpu: '16' }, maxRuntime: { CICD: 43200, Train: 172800 } },
        labels: { 'primus-safe.amd.com/tier-order': '20' },
        annotations: { 'primus-safe.amd.com/display-name': 'Advanced · 2 nodes' },
        references: 3,
      }),
      policy('basic', {
        tier: { name: 'Basic' },
        rules: { maxResources: { gpu: '8' } },
        labels: { 'primus-safe.amd.com/tier-order': '10' },
      }),
      policy('ws-a-alice', {
        tier: { name: 'Basic', personal: true },
        rules: { maxResources: { gpu: '24' } },
      }),
      policy('no-idle', { privilege: { name: 'No idle timeout' }, rules: { idleTime: '-1' } }),
    ])
    expect(tiers.map((t) => t.name)).toEqual(['Basic', 'Advanced'])
    expect(tiers[1].label).toBe('Advanced · 2 nodes')
    expect(tiers[1].references).toBe(3)
    expect(tierSummary(tiers[1])).toBe('GPU 16 · runtime Train 2d, CICD 12h')
  })

  const clustered = [
    policy('basic', {
      tier: { name: 'basic' },
      rules: { maxResources: { gpu: '8' } },
      labels: { 'primus-safe.amd.com/tier-cluster': 'c1' },
    }),
    policy('basic-c2', {
      tier: { name: 'basic' },
      rules: { maxResources: { gpu: '4' } },
      labels: { 'primus-safe.amd.com/tier-cluster': 'c2' },
    }),
    policy('long', { tier: { name: 'long' }, rules: { maxRuntime: { Train: -1 } } }),
  ]

  it('keys tiers by policy name across clusters', () => {
    expect(listTiers(clustered).map((t) => [t.key, t.cluster])).toEqual([
      ['basic', 'c1'],
      ['basic-c2', 'c2'],
      ['long', undefined],
    ])
  })

  it('offers a workspace the tiers of its cluster and of none', () => {
    const tiers = listTiers(clustered, { cluster: 'c2' })
    expect(tiers.map((t) => [t.key, t.policy.name])).toEqual([
      ['basic', 'basic-c2'],
      ['long', 'long'],
    ])
    expect(tierSummary(tiers[1])).toBe('runtime Train no limit')
  })

  it('keeps the first of several policies holding one tier name in a workspace', () => {
    const dup = [...clustered, policy('basic-2', { tier: { name: 'basic' } })]
    expect(listTiers(dup, { cluster: 'c1' }).map((t) => t.policy.name)).toEqual(['basic', 'long'])
  })
})

describe('lowUtilSummary', () => {
  it('describes the rules and the settings that change what happens', () => {
    expect(lowUtilSummary({ disabled: true })).toBe('low-util exempt')
    expect(
      lowUtilSummary({
        mode: 'Average',
        rules: [
          { threshold: 6, window: '30m' },
          { threshold: 10, window: '1h' },
        ],
        notifyBefore: '15m',
        dryRun: true,
      }),
    ).toBe('low-util <6% 30m or <10% 1h, notice 15m, dry run')
    expect(lowUtilSummary({ mode: 'Min', threshold: 5, window: '2h' })).toBe(
      'low-util <5% 2h, least busy node',
    )
  })

  it('keeps a policy with only a low utilization rule from reading as having no rules', () => {
    const [t] = listTiers([
      policy('reclaim', {
        tier: { name: 'reclaim' },
        rules: { lowUtilization: { mode: 'Average', rules: [{ threshold: 5, window: '30m' }] } },
      }),
    ])
    expect(tierSummary(t)).toBe('low-util <5% 30m')
  })
})

describe('personal form', () => {
  it('round-trips personal values', () => {
    const personal = {
      maxResources: { gpu: '24' },
      maxRuntime: { Train: 259200, Ray: -1 },
      idleTime: { Sandbox: '4h' },
    }
    const form = toPersonalForm(personal)
    expect(form.resources.gpu).toEqual({ custom: true, value: '24' })
    expect(form.resources.cpu.custom).toBe(false)
    expect(form.runtime.Train).toEqual({ custom: true, hours: 72, unlimited: false })
    expect(form.runtime.Ray).toEqual({ custom: true, hours: undefined, unlimited: true })
    expect(fromPersonalForm(form)).toEqual(personal)
  })

  it('returns no values when everything follows the tier', () => {
    expect(fromPersonalForm(toPersonalForm())).toEqual({})
  })

  it('refuses a custom value left empty', () => {
    const form = toPersonalForm()
    form.runtime.Train.custom = true
    expect(() => fromPersonalForm(form)).toThrow('Max runtime Train')
  })
})

describe('formatting', () => {
  it('formats timeouts and kinds', () => {
    expect(formatSeconds(-1)).toBe('no limit')
    expect(formatSeconds(7200)).toBe('2h')
    expect(formatSeconds(90)).toBe('90s')
    expect(kindsLabel(undefined)).toBe('all kinds')
    expect(kindsLabel(['Sandbox'])).toBe('Sandbox')
    expect(kindsLabel(['PyTorchJob', 'Sandbox'])).toBe('PyTorchJob, Sandbox')
  })
})

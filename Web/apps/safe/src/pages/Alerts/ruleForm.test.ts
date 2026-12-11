import { describe, expect, it } from 'vitest'
import type { AlertRule } from '@/services/alert/type'
import { ruleFormOf, ruleSpecOf, specOf } from './ruleForm'

const RULE: AlertRule = {
  name: 'gpu-hang',
  type: 'metric',
  severity: 'critical',
  clusters: { names: ['ccs300'] },
  metric: { expr: 'up == 0', for: '1m' },
  labels: { team: 'infra' },
  annotations: { summary: 'GPU hang on {{ $labels.node }}' },
  notification: { channels: ['teams-infra'] },
  disabled: false,
  clusterCount: 2,
  syncedCount: 1,
  clusterStatus: [{ name: 'crusoe', synced: false, message: 'VMRule rejected' }],
  creationTime: '2026-12-20T00:00:00',
}

describe('specOf', () => {
  // A PUT replaces the whole rule: whatever it leaves out is dropped.
  it('keeps every field but the sync status, including ones the console does not know', () => {
    const spec = specOf({ ...RULE, futureField: 'x' } as AlertRule)

    expect(spec).not.toHaveProperty('clusterStatus')
    expect(spec).not.toHaveProperty('creationTime')
    expect(spec).toMatchObject({ name: 'gpu-hang', futureField: 'x' })
  })
})

describe('ruleSpecOf', () => {
  it('sends a rule edited in the form as it was read', () => {
    expect(ruleSpecOf(ruleFormOf(specOf(RULE)))).toEqual(specOf(RULE))
  })

  // The interface refuses a rule carrying the other type's block.
  it('sends only the block of the rule type, without empty parts', () => {
    const form = ruleFormOf(specOf(RULE))
    form.type = 'log'
    form.log.pattern = 'OOMKilled'
    form.subject = { key: 'node', title: '' }
    form.labels.push({ key: ' ', value: 'typing' })
    form.notification.channels = []

    const spec = ruleSpecOf(form)

    expect(spec).not.toHaveProperty('metric')
    expect(spec).not.toHaveProperty('notification')
    expect(spec).toMatchObject({
      log: { source: 'event', targetField: 'message', pattern: 'OOMKilled', window: '5m' },
      subject: { key: 'node', title: 'node' },
      labels: { team: 'infra' },
    })
  })
})

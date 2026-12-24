import { describe, expect, it } from 'vitest'
import type {
  AlertRule,
  AlertRuleSpec,
  NotificationChannel,
  NotificationTemplate,
} from '@/services/alert/type'
import { RULE_NAME_PATTERN, ruleFormOf, ruleSpecOf, specOf, templatesForChannels } from './ruleForm'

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
  generation: 3,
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

  // A PUT replaces the whole rule, so an edit that left out the `fault` block would turn the
  // rule's node isolation off.
  it('sends back the fields the form has no input for', () => {
    const fault = { action: 'isolate', autoRepair: false }
    const form = ruleFormOf({ ...specOf(RULE), fault } as AlertRuleSpec)
    form.severity = 'warning'

    expect(ruleSpecOf(form)).toEqual({ ...specOf(RULE), severity: 'warning', fault })
    expect(ruleSpecOf(ruleFormOf(specOf(RULE)))).not.toHaveProperty('fault')
  })

  // A PUT with the generation read is refused when someone else changed the rule since.
  it('sends the generation read, and none for a new rule', () => {
    expect(ruleSpecOf(ruleFormOf(specOf(RULE))).generation).toBe(3)
    expect(ruleSpecOf(ruleFormOf())).not.toHaveProperty('generation')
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

describe('templatesForChannels', () => {
  const channels = [
    { name: 'teams-infra', type: 'teams' },
    { name: 'teams-gpu', type: 'teams' },
    { name: 'oncall-mail', type: 'email' },
  ] as NotificationChannel[]
  const templates = [
    { name: 'gpu-card', channelType: 'teams' },
    { name: 'plain-mail', channelType: 'email' },
  ] as NotificationTemplate[]
  const offered = (selected: string[]) =>
    templatesForChannels(selected, channels, templates).map((t) => t.name)

  // The interface refuses a rule whose template is of another type than one of its channels.
  it('offers the templates of the one type the channels share, and none otherwise', () => {
    expect(offered(['teams-infra', 'teams-gpu'])).toEqual(['gpu-card'])
    expect(offered(['teams-infra', 'oncall-mail'])).toEqual([])
    expect(offered([])).toEqual([])
  })
})

describe('RULE_NAME_PATTERN', () => {
  it('takes a DNS label of at most 63 characters', () => {
    expect(RULE_NAME_PATTERN.test('gpu-hang-2')).toBe(true)
    expect(RULE_NAME_PATTERN.test('a'.repeat(63))).toBe(true)
    expect(RULE_NAME_PATTERN.test('a'.repeat(64))).toBe(false)
    expect(RULE_NAME_PATTERN.test('GPU_Hang')).toBe(false)
    expect(RULE_NAME_PATTERN.test('gpu-hang-')).toBe(false)
  })
})

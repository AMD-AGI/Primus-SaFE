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
  it('keeps every field but the sync and fault status, including ones the console does not know', () => {
    const faultStatus = { openFaults: 1, isolatedNodes: 1, alertsWithoutNode: 0 }
    const spec = specOf({ ...RULE, faultStatus, futureField: 'x' } as AlertRule)

    expect(spec).not.toHaveProperty('clusterStatus')
    expect(spec).not.toHaveProperty('faultStatus')
    expect(spec).not.toHaveProperty('creationTime')
    expect(spec).toMatchObject({ name: 'gpu-hang', futureField: 'x' })
  })
})

describe('ruleSpecOf', () => {
  it('sends a rule edited in the form as it was read', () => {
    expect(ruleSpecOf(ruleFormOf(specOf(RULE)))).toEqual(specOf(RULE))
  })

  // A PUT replaces the whole rule, so an edit that left out a field a newer interface added would
  // drop it.
  it('sends back the fields the form has no input for', () => {
    const escalation = { after: '30m' }
    const form = ruleFormOf({ ...specOf(RULE), escalation } as AlertRuleSpec)
    form.severity = 'warning'

    expect(ruleSpecOf(form)).toEqual({ ...specOf(RULE), severity: 'warning', escalation })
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

describe('fault', () => {
  const ruleWith = (fault: AlertRuleSpec['fault']) => ruleFormOf({ ...specOf(RULE), fault })

  // An edit that left the fault out would turn the rule's isolation off.
  it('sends the isolation read back with an edit', () => {
    const form = ruleWith({ action: 'taint', autoRepair: false })
    form.severity = 'warning'

    expect(form.fault).toMatchObject({ isolate: true, autoRepair: false })
    expect(ruleSpecOf(form).fault).toEqual({ action: 'taint', autoRepair: false })
  })

  it('isolates with automatic undo when turned on, and only notifies when turned off', () => {
    const form = ruleFormOf(specOf(RULE))
    expect(ruleSpecOf(form)).not.toHaveProperty('fault')

    form.fault.isolate = true
    expect(ruleSpecOf(form).fault).toEqual({ action: 'taint', autoRepair: true })

    const isolating = ruleWith({ action: 'taint' })
    isolating.fault.isolate = false
    expect(ruleSpecOf(isolating)).not.toHaveProperty('fault')
  })

  // The form has no input for a fault that isolates nothing, so it must survive an edit.
  it('keeps a fault that only records, until isolation is turned on', () => {
    const form = ruleWith({ action: '' })
    expect(form.fault.isolate).toBe(false)
    expect(ruleSpecOf(form).fault).toEqual({ action: '', autoRepair: true })

    form.fault.isolate = true
    expect(ruleSpecOf(form).fault).toEqual({ action: 'taint', autoRepair: true })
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

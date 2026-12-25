import type {
  AlertRule,
  AlertRuleSpec,
  ClusterTarget,
  LogRuleSpec,
  LogSource,
  MetricRuleSpec,
  NotificationChannel,
  NotificationTemplate,
  RuleFault,
} from '@/services/alert/type'
import { formatLabelSelector } from '@/utils/labelSelector'

/** A rule's name is a DNS label of at most 63 characters: each cluster names the rule's alerts by it. */
export const RULE_NAME_PATTERN = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/

/** The interface refuses a longer name for a rule with `fault`. */
export const FAULT_RULE_NAME_MAX = 45

/** The fields a log rule can match, fixed by the interface. */
export const LOG_TARGET_FIELDS: Record<LogSource, string[]> = {
  event: [
    'message',
    'reason',
    'event_type',
    'namespace',
    'pod_name',
    'container_name',
    'involved_kind',
    'involved_name',
    'source_host',
    'source_component',
  ],
  container: ['message'],
}

/**
 * A rule without its sync and fault status: what a PUT replaces it with. Fields the console does
 * not know are kept, since a PUT drops whatever it leaves out.
 */
export const specOf = ({
  clusterCount,
  syncedCount,
  clusterStatus,
  faultStatus,
  creationTime,
  ...spec
}: AlertRule): AlertRuleSpec => spec

export const describeCondition = (r: AlertRuleSpec): string => {
  if (r.type === 'metric') return r.metric?.expr ?? '-'
  if (!r.log) return '-'
  const { source, targetField = 'message', patternType, pattern, threshold, window } = r.log
  return `${source} ${targetField} ${patternType} "${pattern}", at least ${threshold} in ${window}`
}

export const describeClusters = (c: ClusterTarget): string =>
  c.selector ? `labels ${formatLabelSelector(c.selector)}` : c.names?.join(', ') || '-'

export interface KeyValue {
  key: string
  value: string
}

export const toPairs = (m?: Record<string, string>): KeyValue[] =>
  Object.entries(m ?? {}).map(([key, value]) => ({ key, value }))

/** Rows without a key are ones still being typed, and are left out. */
export const fromPairs = (pairs: KeyValue[]): Record<string, string> =>
  Object.fromEntries(pairs.filter((p) => p.key.trim()).map((p) => [p.key.trim(), p.value]))

/** The editor's form: both condition blocks are kept, so switching the type loses nothing. */
export interface RuleForm
  extends Pick<
    AlertRuleSpec,
    'name' | 'type' | 'severity' | 'clusters' | 'disabled' | 'generation'
  > {
  metric: Required<MetricRuleSpec>
  log: Required<LogRuleSpec>
  subject: { key: string; title: string }
  labels: KeyValue[]
  annotations: KeyValue[]
  notification: { channels: string[]; template: string }
  /**
   * `recordOnly` is a fault that isolates nothing, which the form has no input for: a rule read
   * with one keeps it unless isolation is turned on.
   */
  fault: { isolate: boolean; autoRepair: boolean; recordOnly: boolean }
  /**
   * The rule's fields the form has no input for. A PUT replaces the whole rule, so they are sent
   * back as read.
   */
  kept: Record<string, unknown>
}

/** The `fault` the form sends; none for a rule that only notifies. */
export const faultOf = ({
  isolate,
  autoRepair,
  recordOnly,
}: RuleForm['fault']): RuleFault | undefined => {
  if (isolate) return { action: 'taint', autoRepair }
  return recordOnly ? { action: '', autoRepair } : undefined
}

/** The fields of a rule the form has an input for. */
const FORM_FIELDS: ReadonlySet<string> = new Set<keyof AlertRuleSpec>([
  'name',
  'type',
  'severity',
  'clusters',
  'disabled',
  'generation',
  'metric',
  'log',
  'subject',
  'labels',
  'annotations',
  'notification',
  'fault',
])

const keptOf = (rule: AlertRuleSpec): Record<string, unknown> =>
  Object.fromEntries(Object.entries(rule).filter(([field]) => !FORM_FIELDS.has(field)))

export const ruleFormOf = (rule?: AlertRuleSpec): RuleForm => ({
  name: rule?.name ?? '',
  type: rule?.type ?? 'metric',
  severity: rule?.severity ?? 'warning',
  // A table row is a reactive proxy, which structuredClone refuses.
  clusters: rule ? JSON.parse(JSON.stringify(rule.clusters)) : { names: [] },
  disabled: rule?.disabled ?? false,
  generation: rule?.generation,
  metric: { expr: '', for: '', keepFiringFor: '', ...rule?.metric },
  log: {
    source: 'event',
    pattern: '',
    patternType: 'contains',
    targetField: 'message',
    threshold: 1,
    window: '5m',
    ...rule?.log,
  },
  subject: { key: '', title: '', ...rule?.subject },
  labels: toPairs(rule?.labels),
  annotations: toPairs(rule?.annotations),
  notification: {
    channels: [...(rule?.notification?.channels ?? [])],
    template: rule?.notification?.template ?? '',
  },
  fault: {
    isolate: rule?.fault?.action === 'taint',
    autoRepair: rule?.fault?.autoRepair ?? true,
    recordOnly: Boolean(rule?.fault) && rule?.fault?.action !== 'taint',
  },
  kept: rule ? JSON.parse(JSON.stringify(keptOf(rule))) : {},
})

/**
 * What the editor sends. The interface refuses a rule carrying the other type's block, so only
 * the block of its type goes, and parts left empty are left out.
 */
export const ruleSpecOf = (f: RuleForm): AlertRuleSpec => {
  const { expr, for: pending, keepFiringFor } = f.metric
  const subjectKey = f.subject.key.trim()
  const { channels, template } = f.notification
  const fault = faultOf(f.fault)
  return {
    ...f.kept,
    name: f.name.trim(),
    type: f.type,
    severity: f.severity,
    clusters: f.clusters.selector
      ? { selector: f.clusters.selector }
      : { names: f.clusters.names ?? [] },
    ...(f.type === 'metric'
      ? {
          metric: {
            expr: expr.trim(),
            ...(pending.trim() ? { for: pending.trim() } : {}),
            ...(keepFiringFor.trim() ? { keepFiringFor: keepFiringFor.trim() } : {}),
          },
        }
      : { log: f.log }),
    ...(subjectKey
      ? { subject: { key: subjectKey, title: f.subject.title.trim() || subjectKey } }
      : {}),
    labels: fromPairs(f.labels),
    annotations: fromPairs(f.annotations),
    ...(channels.length ? { notification: { channels, ...(template ? { template } : {}) } } : {}),
    ...(fault ? { fault } : {}),
    disabled: f.disabled,
    ...(f.generation ? { generation: f.generation } : {}),
  }
}

/**
 * The templates a rule sending to `selected` may name. The interface refuses a template of another
 * type than one of the rule's channels, so channels of different types, or none, leave no choice.
 */
export const templatesForChannels = (
  selected: string[],
  channels: NotificationChannel[],
  templates: NotificationTemplate[],
): NotificationTemplate[] => {
  const types = [...new Set(channels.filter((c) => selected.includes(c.name)).map((c) => c.type))]
  return types.length === 1 ? templates.filter((t) => t.channelType === types[0]) : []
}

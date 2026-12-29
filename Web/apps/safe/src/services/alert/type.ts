import type { LabelSelector } from '@/services/addon/type'

/** `limit` is 100 by default and at most 500. */
export interface ListParams {
  limit?: number
  offset?: number
}

export interface ListResp<T> {
  totalCount: number
  items: T[]
}

// Alerts

export type AlertSeverity = 'critical' | 'warning' | 'info'
export type AlertState = 'firing' | 'resolved'

export type AlertSubject =
  | {
      kind: 'node' | 'cluster'
      name: string
      cluster: string
      /** A node's workspace, when it is in one. */
      workspace?: string
    }
  | {
      kind: 'workload'
      /** The workload's SaFE id; the uid its cluster recorded when SaFE does not know it. */
      name: string
      cluster: string
      /** This and the next two are left out for a workload SaFE does not know. */
      workloadId?: string
      /** SaFE's workload kind, e.g. `PyTorchJob`; it decides which detail page opens. */
      workloadKind?: string
      workspace?: string
    }

/** A cluster that could not be read; the answer still carries the other clusters. */
export interface UnavailableCluster {
  cluster: string
  errorCode: string
  /** With `Primus.00052`: the store that did not answer. */
  store?: string
  /** With `Primus.00053`: the seconds to wait before reading again. */
  retryAfter?: number
}

export interface AlertItem {
  /** `<cluster>.<fingerprint>` */
  id: string
  cluster: string
  fingerprint: string
  rule: string
  name: string
  /** critical, warning or info from SaFE's rules; a data plane's own alerts may carry another. */
  severity: string
  state: AlertState
  silenced: boolean
  /** The silences holding it back. */
  silences: string[]
  subject: AlertSubject
  summary: string
  startsAt: string
  lastSeenAt: string
  endsAt: string | null
  count: number
}

export interface AlertFilter {
  cluster?: string
  state?: AlertState
  /** Several separated by commas. */
  severity?: string
  silenced?: boolean
  silence?: string
  node?: string
  workloadId?: string
  workspace?: string
  rule?: string
  /** The alert's time overlaps since..until; the last 7 days by default, at most 30. */
  since?: string
  until?: string
}

export type AlertQuery = AlertFilter & ListParams

export interface ListAlertsResp extends ListResp<AlertItem> {
  unavailableClusters: UnavailableCluster[]
  /**
   * Clusters whose alerts were read only in part (more than 5000 in the window, or a page that
   * failed): their newest are listed, and `totalCount` counts only those.
   */
  truncatedClusters?: string[]
}

export interface AlertEvent {
  state: AlertState
  time: string
}

export interface AlertDetail extends AlertItem {
  labels: Record<string, string>
  annotations: Record<string, string>
  /** Newest first: the 100 newest firings in the range, each resolved after it fired if it did. */
  events: AlertEvent[]
  /** At most 50. */
  deliveries: DeliveryItem[]
}

/** `other` counts every severity but the three, an empty one included. */
export type SeverityCounts = Record<AlertSeverity | 'other', number>

export interface AlertSummary {
  firing: SeverityCounts
  resolved: SeverityCounts
  silenced: number
  unavailableClusters: UnavailableCluster[]
  truncatedClusters?: string[]
}

// Rules

export type AlertRuleType = 'metric' | 'log'

/** Exactly one of the two is set. */
export interface ClusterTarget {
  names?: string[]
  selector?: LabelSelector
}

export interface MetricRuleSpec {
  expr: string
  for?: string
  keepFiringFor?: string
}

export type LogSource = 'event' | 'container'
export type LogPatternType = 'contains' | 'regex'

export interface LogRuleSpec {
  source: LogSource
  pattern: string
  patternType: LogPatternType
  /** `message` when left out. */
  targetField?: string
  threshold: number
  window: string
}

export interface AlertRuleSpec {
  name: string
  type: AlertRuleType
  severity: AlertSeverity
  clusters: ClusterTarget
  metric?: MetricRuleSpec
  log?: LogRuleSpec
  subject?: { key: string; title: string }
  labels?: Record<string, string>
  annotations?: Record<string, string>
  notification?: { channels: string[]; template?: string }
  /** Without it the rule only notifies. */
  fault?: RuleFault
  disabled: boolean
  /**
   * The generation of the spec as read. A PUT carrying it is refused with 409 when the rule
   * changed since; one without it replaces the rule whatever changed.
   */
  generation?: number
}

/** A rule's alerts make one fault per node. */
export interface RuleFault {
  /** `taint` isolates the node; an empty or missing action only records the fault. */
  action?: 'taint' | ''
  /** `true` when left out: the isolation ends 5 minutes after all the node's alerts resolve. */
  autoRepair?: boolean
}

export interface RuleFaultStatus {
  openFaults: number
  isolatedNodes: number
  /** Alerts without a `node` label, or whose node is not in the cluster: they make no fault. */
  alertsWithoutNode: number
}

export interface RuleClusterStatus {
  name: string
  synced: boolean
  /** Why the rule is not synced; left out when there is nothing to say. */
  message?: string
}

export interface AlertRule extends AlertRuleSpec {
  clusterCount: number
  syncedCount: number
  clusterStatus: RuleClusterStatus[]
  /** Left out when the rule has no `fault`. */
  faultStatus?: RuleFaultStatus
  creationTime: string
}

export interface AlertRuleQuery extends ListParams {
  type?: AlertRuleType
  severity?: AlertSeverity
  disabled?: boolean
}

export interface ValidateRuleResp {
  valid: boolean
  errors: string[]
  sampleMatched?: boolean
}

// Silences

export type SilenceState = 'active' | 'pending' | 'expired'

export interface SilenceMatcher {
  name: string
  value: string
  isRegex: boolean
}

export interface SilenceSpec {
  name: string
  matchers: SilenceMatcher[]
  startsAt: string
  endsAt: string
  comment: string
}

export interface Silence extends SilenceSpec {
  state: SilenceState
  createdBy: string
  creationTime: string
}

/**
 * A member sees the silences acting on the alerts they can see. The clusters whose alerts could
 * not be read, or were read only in part, are listed: silences acting on them may be missing.
 */
export interface ListSilencesResp extends ListResp<Silence> {
  unavailableClusters?: UnavailableCluster[]
  truncatedClusters?: string[]
}

export interface SilenceQuery extends ListParams {
  state?: SilenceState
}

// Notification channels

export type ChannelType = 'teams' | 'webhook' | 'email'

export interface ChannelSpec {
  name: string
  type: ChannelType
  /** Write-only: sent to set or replace the address, never returned. Leaving it out of a PUT keeps the old one. */
  url?: string
  /** E-mail channels only. */
  recipients?: string[]
  defaultTemplate?: string
  disabled: boolean
  /**
   * One of the channels that receive the alerts of no rule: node checks and the data plane's own
   * alerts. Left out of a PUT, it stays as it is.
   */
  default?: boolean
  /** On a PUT, the version as read: the change is refused with 409 when the channel changed since. */
  resourceVersion?: string
}

export interface NotificationChannel extends Omit<ChannelSpec, 'url'> {
  urlSet: boolean
  /** Its address could not be read, so whether one is set is not known; `urlSet` is false. */
  urlUnreadable?: boolean
  default: boolean
  /** The rules that reference it. */
  references: string[]
  creationTime: string
  resourceVersion: string
}

export interface ChannelTestResp {
  delivered: boolean
  statusCode: number
  error: string
}

// Notification templates

export type TemplateFormat = 'json' | 'text'

export interface TemplateSpec {
  name: string
  channelType: ChannelType
  format: TemplateFormat
  body: string
  /** On a PUT, the version as read: the change is refused with 409 when the template changed since. */
  resourceVersion?: string
}

export interface NotificationTemplate extends TemplateSpec {
  /** The channels and rules that reference it. */
  references: string[]
  creationTime: string
  resourceVersion: string
}

export interface PreviewTemplateReq extends Omit<TemplateSpec, 'name'> {
  /** Fields that override the built-in sample alert. */
  alert?: Record<string, unknown>
}

export interface PreviewTemplateResp {
  rendered: string
  valid: boolean
  errors: string[]
}

// Sending records

/** `merged`: the alert went out in another alert's notification, named by `mergedInto`. */
export type DeliveryStatus = 'sent' | 'failed' | 'pending' | 'merged'
export type DeliveryKind = 'alert' | 'test'

export interface DeliveryItem {
  id: string
  alertId: string
  kind: DeliveryKind
  channel: string
  /** E-mail only: the message's recipients, separated by commas. */
  recipient: string
  state: AlertState
  status: DeliveryStatus
  statusCode: number
  attempts: number
  error: string
  time: string
  /** Every alert a notification of several told of, its own first. */
  mergedAlerts?: string[]
  mergedInto?: string
}

export interface DeliveryQuery extends ListParams {
  alertId?: string
  channel?: string
  status?: DeliveryStatus
  kind?: DeliveryKind
  since?: string
  until?: string
}

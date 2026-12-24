import type { LocationQuery, RouteLocationRaw } from 'vue-router'
import type {
  AlertDetail,
  AlertFilter,
  AlertSeverity,
  AlertState,
  DeliveryStatus,
  Silence,
  SilenceMatcher,
  SilenceSpec,
  SilenceState,
  UnavailableCluster,
} from '@/services/alert/type'
import { KindPathMap, type WorkloadKind } from '@/services/workload/type'
import { DATA_PLANE_BUSY_ERROR_CODE, describeDataPlaneFailure } from '@/utils/httpStatus'

export const SEVERITIES: AlertSeverity[] = ['critical', 'warning', 'info']
export const SEVERITY_FILTERS = SEVERITIES.map((value) => ({ text: value, value }))

export const SEVERITY_TAG: Record<AlertSeverity, 'danger' | 'warning' | 'info'> = {
  critical: 'danger',
  warning: 'warning',
  info: 'info',
}

export const STATE_TAG: Record<AlertState, 'danger' | 'success'> = {
  firing: 'danger',
  resolved: 'success',
}

export const DELIVERY_STATUS_TAG: Record<
  DeliveryStatus,
  'success' | 'danger' | 'warning' | 'info'
> = {
  sent: 'success',
  failed: 'danger',
  pending: 'warning',
  merged: 'info',
}

export const SILENCE_STATE_TAG: Record<SilenceState, 'primary' | 'warning' | 'info'> = {
  active: 'primary',
  pending: 'warning',
  expired: 'info',
}

export const formatMatcher = (m: SilenceMatcher) => `${m.name}${m.isRegex ? '=~' : '='}${m.value}`

/**
 * The matchers that hold back this alert alone. A silence is matched against an alert's labels
 * together with its name, with `cluster` naming the SaFE cluster; a cluster label of the alert's
 * own that differs is matched as `exported_cluster`.
 */
export const silenceMatchersOf = (
  a: Pick<AlertDetail, 'labels' | 'rule' | 'cluster'>,
): SilenceMatcher[] => {
  const own = a.labels.cluster
  return Object.entries({
    ...a.labels,
    alertname: a.rule,
    ...(own && own !== a.cluster ? { exported_cluster: own } : {}),
    cluster: a.cluster,
  }).map(([name, value]) => ({ name, value, isRegex: false }))
}

/** The create dialog's form, with the picker's dates. */
export interface SilenceForm {
  name: string
  matchers: SilenceMatcher[]
  startsAt: Date
  endsAt: Date
  comment: string
}

const NEW_SILENCE_MS = 2 * 3_600_000

/**
 * A new silence runs from now for two hours. One made from an existing silence copies its
 * matchers and comment, which is how a silence is changed: the interface has no update.
 */
export const newSilenceForm = (
  from?: Pick<Silence, 'matchers' | 'comment'>,
  now = new Date(),
): SilenceForm => ({
  name: '',
  matchers: from
    ? from.matchers.map((m) => ({ ...m }))
    : [{ name: 'alertname', value: '', isRegex: false }],
  startsAt: now,
  endsAt: new Date(now.getTime() + NEW_SILENCE_MS),
  comment: from?.comment ?? '',
})

export const silenceSpecOf = (f: SilenceForm): SilenceSpec => ({
  name: f.name.trim(),
  matchers: f.matchers.map((m) => ({ ...m, name: m.name.trim() })),
  startsAt: f.startsAt.toISOString(),
  endsAt: f.endsAt.toISOString(),
  comment: f.comment.trim(),
})

/** The lists' time windows in days; the alert list reads at most 30. */
export const WINDOW_DAYS = { '24h': 1, '7d': 7, '30d': 30 } as const
export type AlertWindow = keyof typeof WINDOW_DAYS
export const DEFAULT_WINDOW: AlertWindow = '7d'
export const WINDOW_LABEL: Record<AlertWindow, string> = {
  '24h': 'Last 24 hours',
  '7d': 'Last 7 days',
  '30d': 'Last 30 days',
}

/** Filters a link or a page sets rather than the filter bar; the list shows them as tags. */
export const SCOPE_FILTERS = {
  rule: 'Rule',
  node: 'Node',
  workloadId: 'Workload',
  workspace: 'Workspace',
  silence: 'Silence',
} as const
export type ScopeKey = keyof typeof SCOPE_FILTERS

const DAY_MS = 86_400_000

export const windowRange = (w: AlertWindow, now = new Date()) => ({
  since: new Date(now.getTime() - WINDOW_DAYS[w] * DAY_MS).toISOString(),
  until: now.toISOString(),
})

const text = (v: LocationQuery[string]) => (typeof v === 'string' && v ? v : undefined)

export const windowOf = (q: LocationQuery, fallback: AlertWindow = DEFAULT_WINDOW): AlertWindow => {
  const w = text(q.window)
  return w && w in WINDOW_DAYS ? (w as AlertWindow) : fallback
}

export const severitiesOf = (q: LocationQuery): AlertSeverity[] =>
  (text(q.severity)?.split(',') ?? []).filter((s): s is AlertSeverity =>
    SEVERITIES.includes(s as AlertSeverity),
  )

/**
 * The list's filter, kept in the route query so a link or a refresh opens the same list. A value
 * the interface would refuse is dropped rather than sent, so a hand-edited link still opens.
 */
export const filterFromQuery = (q: LocationQuery, now = new Date()): AlertFilter => {
  const state = text(q.state)
  const silenced = text(q.silenced)
  const severity = severitiesOf(q).join(',')
  return {
    cluster: text(q.cluster),
    state: state === 'firing' || state === 'resolved' ? state : undefined,
    severity: severity || undefined,
    silenced: silenced === 'true' ? true : silenced === 'false' ? false : undefined,
    rule: text(q.rule),
    node: text(q.node),
    workloadId: text(q.workloadId),
    workspace: text(q.workspace),
    silence: text(q.silence),
    ...windowRange(windowOf(q), now),
  }
}

export const nodeRoute = (name: string): RouteLocationRaw => ({
  path: '/nodedetail',
  query: { id: name },
})

/**
 * The detail page of a workload's kind; none for a workload SaFE does not know, which comes
 * without a kind and an id, nor for a kind the console has no page for.
 */
export const workloadRoute = (kind?: string, workloadId?: string): RouteLocationRaw | undefined => {
  const base = kind && KindPathMap[kind as WorkloadKind]
  return base && workloadId ? { path: `${base}/detail`, query: { id: workloadId } } : undefined
}

/** "crusoe (data plane busy), ccs300 (data unavailable)" */
export const unavailableText = (clusters: UnavailableCluster[]): string =>
  clusters
    .map((c) => {
      const { title } = describeDataPlaneFailure(
        c.errorCode === DATA_PLANE_BUSY_ERROR_CODE
          ? { kind: 'busy' }
          : { kind: 'unavailable', store: c.store },
      )
      return `${c.cluster} (${title.toLowerCase()})`
    })
    .join(', ')

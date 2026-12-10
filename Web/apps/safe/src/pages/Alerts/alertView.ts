import type { LocationQuery, RouteLocationRaw } from 'vue-router'
import type {
  AlertFilter,
  AlertSeverity,
  AlertState,
  DeliveryStatus,
  UnavailableCluster,
} from '@/services/alert/type'
import { KindPathMap, type WorkloadKind } from '@/services/workload/type'
import { DATA_PLANE_BUSY_ERROR_CODE, describeDataPlaneFailure } from '@/utils/httpStatus'

export const SEVERITIES: AlertSeverity[] = ['critical', 'warning', 'info']

export const SEVERITY_TAG: Record<AlertSeverity, 'danger' | 'warning' | 'info'> = {
  critical: 'danger',
  warning: 'warning',
  info: 'info',
}

export const STATE_TAG: Record<AlertState, 'danger' | 'success'> = {
  firing: 'danger',
  resolved: 'success',
}

export const DELIVERY_STATUS_TAG: Record<DeliveryStatus, 'success' | 'danger' | 'warning'> = {
  sent: 'success',
  failed: 'danger',
  pending: 'warning',
}

/** The list's time windows in days; the interface reads at most 30. */
export const WINDOW_DAYS = { '24h': 1, '7d': 7, '30d': 30 } as const
export type AlertWindow = keyof typeof WINDOW_DAYS
export const DEFAULT_WINDOW: AlertWindow = '7d'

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

const text = (v: LocationQuery[string]) => (typeof v === 'string' && v ? v : undefined)

export const windowOf = (q: LocationQuery): AlertWindow => {
  const w = text(q.window)
  return w && w in WINDOW_DAYS ? (w as AlertWindow) : DEFAULT_WINDOW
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
    since: new Date(now.getTime() - WINDOW_DAYS[windowOf(q)] * DAY_MS).toISOString(),
    until: now.toISOString(),
  }
}

export const nodeRoute = (name: string): RouteLocationRaw => ({
  path: '/nodedetail',
  query: { id: name },
})

/** A workload's detail page depends on its kind, which an alert's subject does not carry. */
export const workloadRoute = (
  kind: string | undefined,
  workloadId: string,
): RouteLocationRaw | undefined => {
  const base = KindPathMap[kind as WorkloadKind]
  return base ? { path: `${base}/detail`, query: { id: workloadId } } : undefined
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

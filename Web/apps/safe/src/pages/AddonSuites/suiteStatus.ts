import type {
  AddonHealth,
  AddonSuiteDetail,
  LabelSelector,
  SuiteClusterPhase,
  SuiteClusterStatus,
  SuiteServiceFailure,
  SuiteServiceStatus,
} from '@/services'

export type TagType = 'success' | 'warning' | 'danger' | 'info' | 'primary'

/** How loud a state is drawn: only `bad`, `warn` and `active` carry colour in dense views. */
export type Tone = 'ok' | 'warn' | 'bad' | 'active' | 'idle'

export const TONE_COLOR: Record<Tone, string> = {
  ok: 'var(--el-color-success)',
  warn: 'var(--el-color-warning)',
  bad: 'var(--el-color-danger)',
  active: 'var(--el-color-primary)',
  idle: 'var(--el-text-color-placeholder)',
}

const CLUSTER_PHASE_TONE: Record<SuiteClusterPhase, Tone> = {
  Ready: 'ok',
  Degraded: 'warn',
  Failed: 'bad',
  Installing: 'active',
  Upgrading: 'active',
  Uninstalling: 'active',
  Pending: 'idle',
}

/** Most urgent first; also the order of the segments in the progress bar after Ready. */
export const URGENCY: SuiteClusterPhase[] = [
  'Failed',
  'Degraded',
  'Installing',
  'Upgrading',
  'Uninstalling',
  'Pending',
  'Ready',
]

export const clusterPhaseTone = (phase?: string): Tone =>
  CLUSTER_PHASE_TONE[phase as SuiteClusterPhase] ?? 'idle'

export interface HealthView {
  label: string
  tag: TagType
}

/** Addon health as shown in a table cell; `undefined` health means the first probe has not run yet. */
export const addonHealthView = (health?: AddonHealth): HealthView => {
  if (!health) return { label: '-', tag: 'info' }
  if (health.status === 'True') return { label: 'Healthy', tag: 'success' }
  if (health.status === 'False') return { label: health.reason || 'Unhealthy', tag: 'danger' }
  return { label: health.reason || 'Unknown', tag: 'info' }
}

export interface PhaseSegment {
  phase: SuiteClusterPhase
  count: number
  tone: Tone
}

export interface SuiteProgress {
  total: number
  ready: number
  /** Non-empty phases, Ready first, then from most to least urgent. */
  segments: PhaseSegment[]
  /** Failed and Degraded counts, the only ones called out in text. */
  problems: PhaseSegment[]
}

export const suiteProgress = (
  phases: Partial<Record<SuiteClusterPhase, number>>,
): SuiteProgress => {
  const order: SuiteClusterPhase[] = ['Ready', ...URGENCY.filter((p) => p !== 'Ready')]
  const segments = order
    .map((phase) => ({ phase, count: phases[phase] ?? 0, tone: clusterPhaseTone(phase) }))
    .filter((s) => s.count > 0)
  return {
    total: segments.reduce((n, s) => n + s.count, 0),
    ready: phases.Ready ?? 0,
    segments,
    problems: segments.filter((s) => s.phase === 'Failed' || s.phase === 'Degraded'),
  }
}

export const countClusterPhases = (rows: SuiteClusterStatus[]) =>
  rows.reduce<Partial<Record<SuiteClusterPhase, number>>>((acc, r) => {
    acc[r.phase] = (acc[r.phase] ?? 0) + 1
    return acc
  }, {})

const urgencyRank = (phase: string) => {
  const i = URGENCY.indexOf(phase as SuiteClusterPhase)
  return i < 0 ? URGENCY.length : i
}

export interface CellView {
  label: string
  tone: Tone
  /** Quiet cells are drawn as a small dot or a dash, without text colour. */
  quiet: boolean
}

export const serviceCellView = (s: SuiteServiceStatus): CellView => {
  switch (s.phase) {
    case 'Ready':
      return s.healthy === false
        ? { label: 'Unhealthy', tone: 'warn', quiet: false }
        : { label: 'Ready', tone: 'ok', quiet: true }
    case 'Failed':
      return { label: 'Failed', tone: 'bad', quiet: false }
    case 'Blocked':
      return { label: 'Blocked', tone: 'warn', quiet: false }
    case 'Installing':
    case 'Uninstalling':
      return { label: s.phase, tone: 'active', quiet: false }
    case 'Disabled':
      return { label: 'Disabled', tone: 'idle', quiet: true }
    default:
      return { label: s.phase || 'Pending', tone: 'idle', quiet: true }
  }
}

export interface SuiteMatrix {
  services: string[]
  rows: SuiteClusterStatus[]
  cell: (cluster: string, service: string) => SuiteServiceStatus
}

/**
 * Lays the suite out as clusters x services. Columns follow the suite's service list; rows are the
 * clusters in status plus any named cluster the controller has not reported yet, most urgent first.
 * A service the controller has not written for a cluster yet is shown as Pending, or Disabled when it
 * is off in the spec.
 */
export const buildSuiteMatrix = (detail: AddonSuiteDetail): SuiteMatrix => {
  const services = detail.services.map((s) => s.name)
  const disabled = new Set(detail.services.filter((s) => !s.enabled).map((s) => s.name))
  const rows: SuiteClusterStatus[] = [...(detail.clusters ?? [])]
  const reported = new Set(rows.map((c) => c.name))
  for (const name of detail.clusterSelector?.names ?? []) {
    if (!reported.has(name)) rows.push({ name, phase: 'Pending', retryPending: false })
  }
  rows.sort((a, b) => urgencyRank(a.phase) - urgencyRank(b.phase) || a.name.localeCompare(b.name))

  const byCluster = new Map(
    rows.map((c) => [c.name, new Map((c.services ?? []).map((s) => [s.name, s]))]),
  )
  const cell = (cluster: string, service: string): SuiteServiceStatus =>
    byCluster.get(cluster)?.get(service) ?? {
      name: service,
      phase: disabled.has(service) ? 'Disabled' : 'Pending',
    }
  return { services, rows, cell }
}

export type IssueKind = 'failed' | 'unhealthy' | 'working' | 'blocked' | 'waiting'

export interface IssueLine {
  kind: IssueKind
  tone: Tone
  /** Services sharing this line; blocked and waiting services are grouped by their reason. */
  services: string[]
  text: string
  since?: string
}

export interface ClusterSummary {
  /** False until the controller has written any service for the cluster. */
  reported: boolean
  enabled: number
  ready: number
  /** Most urgent first; a healthy cluster has none. */
  issues: IssueLine[]
}

const ISSUE_ORDER: IssueKind[] = ['failed', 'unhealthy', 'working', 'blocked', 'waiting']
const UNHEALTHY_PREFIX = 'the Addon reports Healthy=False: '

/** Reduces a cluster to what needs attention: ready services are counted, not listed. */
export const summarizeCluster = (
  cluster: SuiteClusterStatus,
  matrix: Pick<SuiteMatrix, 'services' | 'cell'>,
): ClusterSummary => {
  const issues: IssueLine[] = []
  const grouped = new Map<string, IssueLine>()
  const group = (kind: IssueKind, service: string, text: string) => {
    const key = `${kind}\n${text}`
    const line = grouped.get(key)
    if (line) return void line.services.push(service)
    const created: IssueLine = { kind, tone: 'idle', services: [service], text }
    grouped.set(key, created)
    issues.push(created)
  }

  let enabled = 0
  let ready = 0
  for (const name of matrix.services) {
    const s = matrix.cell(cluster.name, name)
    if (s.phase === 'Disabled') continue
    enabled++
    switch (s.phase) {
      case 'Ready':
        ready++
        if (s.healthy === false) {
          const text = (s.message ?? '').replace(UNHEALTHY_PREFIX, '') || 'unhealthy'
          issues.push({ kind: 'unhealthy', tone: 'warn', services: [name], text })
        }
        break
      case 'Failed':
        issues.push({ kind: 'failed', tone: 'bad', services: [name], text: s.message || 'failed' })
        break
      case 'Installing':
      case 'Uninstalling':
        issues.push({
          kind: 'working',
          tone: 'active',
          services: [name],
          text: s.message || s.phase.toLowerCase(),
          since: s.startedAt,
        })
        break
      case 'Blocked':
        group('blocked', name, s.message || 'blocked')
        break
      default:
        group('waiting', name, s.message || 'not started')
    }
  }
  issues.sort((a, b) => ISSUE_ORDER.indexOf(a.kind) - ISSUE_ORDER.indexOf(b.kind))
  return { reported: (cluster.services?.length ?? 0) > 0, enabled, ready, issues }
}

export interface FailureView {
  label: string
  /** How the service gets out of Failed; empty for a reason this page does not know. */
  recovery: string
}

const FAILURE_VIEW: Record<SuiteServiceFailure, FailureView> = {
  Timeout: {
    label: 'Timed out',
    recovery:
      'Turns Ready by itself if it gets ready later. Once the cause is fixed, Retry restarts the wait.',
  },
  HelmFailed: {
    label: 'Helm failed',
    recovery:
      'The Addon controller keeps running helm again; the service recovers once helm succeeds.',
  },
  NameConflict: {
    label: 'Name conflict',
    recovery: 'Another Addon has this name. The service is installed once that Addon is removed.',
  },
  ReleaseConflict: {
    label: 'Release conflict',
    recovery:
      'Another Addon drives this helm release. The service is installed once that Addon is removed.',
  },
  InvalidValues: {
    label: 'Invalid values',
    recovery: "The suite's values for this service do not render; the suite has to be changed.",
  },
  NamespaceMoved: {
    label: 'Namespace moved',
    recovery:
      "The service's release still runs in its old namespace. An administrator sets the namespace back, or removes the service and adds it again once its Addon is gone.",
  },
}

export const failureView = (reason?: string): FailureView | undefined =>
  reason
    ? (FAILURE_VIEW[reason as SuiteServiceFailure] ?? { label: reason, recovery: '' })
    : undefined

const parseTime = (raw: string) => Date.parse(/([zZ]|[+-]\d{2}:\d{2})$/.test(raw) ? raw : `${raw}Z`)

/** Elapsed time of a finished install or upgrade, e.g. "19m 0s"; "-" while it is still running. */
export const formatDuration = (startedAt?: string, finishedAt?: string): string => {
  if (!startedAt || !finishedAt) return '-'
  const secs = Math.round((parseTime(finishedAt) - parseTime(startedAt)) / 1000)
  if (!Number.isFinite(secs) || secs < 0) return '-'
  const h = Math.floor(secs / 3600)
  const m = Math.floor((secs % 3600) / 60)
  const s = secs % 60
  if (h) return `${h}h ${m}m`
  if (m) return `${m}m ${s}s`
  return `${s}s`
}

/**
 * Retry only restarts the wait of failed services, so it helps only a service that timed out. An unreachable
 * cluster is Pending and keeps its last service states, and the controller drops a retry for it; the API
 * refuses a retry on a paused suite.
 */
export const canRetryCluster = (
  suite: Pick<AddonSuiteDetail, 'paused'>,
  cluster: SuiteClusterStatus,
): boolean =>
  !suite.paused &&
  cluster.phase === 'Failed' &&
  (cluster.services ?? []).some((s) => s.phase === 'Failed' && s.reason === 'Timeout')

export interface VersionDrift {
  cluster: string
  version: string
}

/** Clusters whose deployed version of a service is not the suite's target, e.g. during an upgrade. */
export const versionDrift = (
  matrix: Pick<SuiteMatrix, 'rows' | 'cell'>,
  service: string,
  target: string,
): VersionDrift[] =>
  matrix.rows.flatMap((row) => {
    const version = matrix.cell(row.name, service).version
    return version && version !== target ? [{ cluster: row.name, version }] : []
  })

export const formatLabelSelector = (selector?: LabelSelector): string => {
  if (!selector) return '-'
  const parts = Object.entries(selector.matchLabels ?? {}).map(([k, v]) => `${k}=${v}`)
  for (const e of selector.matchExpressions ?? []) {
    const values = e.values?.length ? ` (${e.values.join(', ')})` : ''
    parts.push(`${e.key} ${e.operator}${values}`)
  }
  return parts.length ? parts.join(', ') : '-'
}

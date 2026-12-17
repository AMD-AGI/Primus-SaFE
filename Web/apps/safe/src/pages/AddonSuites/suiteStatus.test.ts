import { describe, expect, it } from 'vitest'
import type {
  AddonSuiteDetail,
  SuiteClusterPhase,
  SuiteClusterStatus,
  SuiteServiceFailure,
} from '@/services'
import {
  addonHealthView,
  buildSuiteMatrix,
  canRetryCluster,
  countClusterPhases,
  formatDuration,
  formatLabelSelector,
  serviceCellView,
  suiteProgress,
  summarizeCluster,
  versionDrift,
} from './suiteStatus'

const detail = (): AddonSuiteDetail => ({
  name: 'dataplane',
  namespace: 'primus-safe-dataplane',
  paused: false,
  ready: false,
  clusterSelector: { names: ['ccs300', 'global', 'test-1', 'crusoe'] },
  services: [
    {
      name: 'postgres',
      namespace: 'primus-safe-dataplane',
      chart: { url: 'oci://x/postgres', version: '0.1.0' },
      enabled: true,
    },
    {
      name: 'telemetry-gateway',
      namespace: 'primus-safe-dataplane',
      chart: { url: 'oci://x/telemetry-gateway', version: '0.1.0' },
      dependsOn: ['postgres'],
      enabled: true,
    },
    {
      name: 'fluent-bit',
      namespace: 'primus-safe-dataplane',
      chart: { url: 'oci://x/fluent-bit', version: '0.1.0' },
      enabled: false,
    },
  ],
  clusters: [
    {
      name: 'global',
      phase: 'Ready',
      retryPending: false,
      services: [{ name: 'postgres', phase: 'Ready', addon: 'global-postgres', healthy: true }],
    },
    {
      name: 'ccs300',
      phase: 'Failed',
      retryPending: false,
      services: [
        { name: 'postgres', phase: 'Failed', addon: 'ccs300-postgres', reason: 'HelmFailed' },
        { name: 'telemetry-gateway', phase: 'Blocked', message: 'waiting for postgres' },
      ],
    },
    { name: 'crusoe', phase: 'Degraded', retryPending: false },
  ],
})

describe('buildSuiteMatrix', () => {
  it('uses the suite service list as columns, in its order', () => {
    expect(buildSuiteMatrix(detail()).services).toEqual([
      'postgres',
      'telemetry-gateway',
      'fluent-bit',
    ])
  })

  it('lists every selected cluster, most urgent first', () => {
    const { rows } = buildSuiteMatrix(detail())
    expect(rows.map((r) => [r.name, r.phase])).toEqual([
      ['ccs300', 'Failed'],
      ['crusoe', 'Degraded'],
      ['test-1', 'Pending'],
      ['global', 'Ready'],
    ])
  })

  it('returns the reported service status of a cell', () => {
    const { cell } = buildSuiteMatrix(detail())
    expect(cell('ccs300', 'telemetry-gateway')).toMatchObject({
      phase: 'Blocked',
      message: 'waiting for postgres',
    })
  })

  it('fills unreported cells with Pending, or Disabled when the service is off', () => {
    const { cell } = buildSuiteMatrix(detail())
    expect(cell('global', 'telemetry-gateway').phase).toBe('Pending')
    expect(cell('test-1', 'postgres').phase).toBe('Pending')
    expect(cell('global', 'fluent-bit').phase).toBe('Disabled')
  })

  it('handles a suite selected by labels with no status yet', () => {
    const d = detail()
    d.clusters = undefined
    d.clusterSelector = { selector: { matchLabels: { tier: 'prod' } } }
    const m = buildSuiteMatrix(d)
    expect(m.rows).toEqual([])
    expect(m.cell('any', 'postgres').phase).toBe('Pending')
  })
})

describe('suiteProgress', () => {
  it('puts Ready first, then the rest by urgency, and calls out only failed and degraded', () => {
    const p = suiteProgress({ Pending: 1, Ready: 2, Installing: 1, Failed: 1, Degraded: 1 })
    expect(p.total).toBe(6)
    expect(p.ready).toBe(2)
    expect(p.segments.map((s) => s.phase)).toEqual([
      'Ready',
      'Failed',
      'Degraded',
      'Installing',
      'Pending',
    ])
    expect(p.problems.map((s) => [s.phase, s.count])).toEqual([
      ['Failed', 1],
      ['Degraded', 1],
    ])
  })

  it('takes the total from the counts', () => {
    expect(suiteProgress({ Ready: 2 }).total).toBe(2)
    expect(suiteProgress({}).segments).toEqual([])
  })

  it('counts the phases of the matrix rows', () => {
    expect(countClusterPhases(buildSuiteMatrix(detail()).rows)).toEqual({
      Failed: 1,
      Degraded: 1,
      Pending: 1,
      Ready: 1,
    })
  })
})

describe('serviceCellView', () => {
  it('keeps healthy, pending and disabled cells quiet', () => {
    expect(serviceCellView({ name: 's', phase: 'Ready', healthy: true }).quiet).toBe(true)
    expect(serviceCellView({ name: 's', phase: 'Ready' }).quiet).toBe(true)
    expect(serviceCellView({ name: 's', phase: 'Pending' }).quiet).toBe(true)
    expect(serviceCellView({ name: 's', phase: 'Disabled' })).toMatchObject({
      label: 'Disabled',
      quiet: true,
    })
  })

  it('draws problems and work in progress in colour', () => {
    expect(serviceCellView({ name: 's', phase: 'Ready', healthy: false })).toEqual({
      label: 'Unhealthy',
      tone: 'warn',
      quiet: false,
    })
    expect(serviceCellView({ name: 's', phase: 'Failed' }).tone).toBe('bad')
    expect(serviceCellView({ name: 's', phase: 'Blocked' }).tone).toBe('warn')
    expect(serviceCellView({ name: 's', phase: 'Installing' }).tone).toBe('active')
  })
})

describe('summarizeCluster', () => {
  const big = (): AddonSuiteDetail => {
    const d = detail()
    d.services.push(
      {
        name: 'observability-api',
        namespace: 'x',
        chart: { url: 'x', version: '1' },
        enabled: true,
      },
      { name: 'opensearch', namespace: 'x', chart: { url: 'x', version: '1' }, enabled: true },
      { name: 'gpu-exporter', namespace: 'x', chart: { url: 'x', version: '1' }, enabled: true },
    )
    d.clusters!.push({
      name: 'mixed',
      phase: 'Degraded',
      retryPending: false,
      services: [
        { name: 'postgres', phase: 'Failed', message: 'helm reports the release as failed' },
        { name: 'telemetry-gateway', phase: 'Blocked', message: 'waiting for postgres' },
        { name: 'observability-api', phase: 'Blocked', message: 'waiting for postgres' },
        {
          name: 'opensearch',
          phase: 'Ready',
          healthy: false,
          message: 'the Addon reports Healthy=False: statefulset opensearch-master: 2/3 ready',
        },
        {
          name: 'gpu-exporter',
          phase: 'Installing',
          message: 'daemonset gpu-exporter is not ready',
          startedAt: 't0',
        },
        { name: 'fluent-bit', phase: 'Disabled' },
      ],
    })
    return d
  }

  it('lists only what needs attention, most urgent first, one line per blocked reason', () => {
    const m = buildSuiteMatrix(big())
    const s = summarizeCluster(m.rows.find((r) => r.name === 'mixed')!, m)
    expect(s).toMatchObject({ reported: true, enabled: 5, ready: 1 })
    expect(s.issues.map((i) => [i.kind, i.services, i.text])).toEqual([
      ['failed', ['postgres'], 'helm reports the release as failed'],
      ['unhealthy', ['opensearch'], 'statefulset opensearch-master: 2/3 ready'],
      ['working', ['gpu-exporter'], 'daemonset gpu-exporter is not ready'],
      ['blocked', ['telemetry-gateway', 'observability-api'], 'waiting for postgres'],
    ])
    expect(s.issues[2].since).toBe('t0')
  })

  it('has no issues for a cluster whose services are all ready and healthy', () => {
    const d = detail()
    d.services = d.services.slice(0, 1)
    const m = buildSuiteMatrix(d)
    const s = summarizeCluster(m.rows.find((r) => r.name === 'global')!, m)
    expect(s).toEqual({ reported: true, enabled: 1, ready: 1, issues: [] })
  })

  it('marks a cluster the controller has not reported', () => {
    const m = buildSuiteMatrix(detail())
    const s = summarizeCluster(m.rows.find((r) => r.name === 'test-1')!, m)
    expect(s.reported).toBe(false)
    expect(s.issues).toEqual([
      {
        kind: 'waiting',
        tone: 'idle',
        services: ['postgres', 'telemetry-gateway'],
        text: 'not started',
      },
    ])
  })
})

describe('formatDuration', () => {
  it('formats a finished run and leaves a running one blank', () => {
    expect(formatDuration('2026-12-08T02:01:00', '2026-12-08T02:20:00')).toBe('19m 0s')
    expect(formatDuration('2026-12-08T02:01:00Z', '2026-12-08T02:01:42Z')).toBe('42s')
    expect(formatDuration('2026-12-08T02:00:00', '2026-12-08T04:05:00')).toBe('2h 5m')
    expect(formatDuration('2026-12-08T02:01:00', undefined)).toBe('-')
  })
})

describe('canRetryCluster', () => {
  const cluster = (
    reason: SuiteServiceFailure,
    phase: SuiteClusterPhase = 'Failed',
  ): SuiteClusterStatus => ({
    name: 'a',
    phase,
    retryPending: false,
    services: [
      { name: 'postgres', phase: 'Failed', reason },
      { name: 'telemetry-gateway', phase: 'Blocked', message: 'waiting for postgres' },
    ],
  })

  const running = { paused: false }

  it('offers retry only when a failed service timed out', () => {
    expect(canRetryCluster(running, cluster('Timeout'))).toBe(true)
    const noRetry = [
      'HelmFailed',
      'NameConflict',
      'ReleaseConflict',
      'InvalidValues',
      'NamespaceMoved',
    ] as const
    expect(noRetry.some((reason) => canRetryCluster(running, cluster(reason)))).toBe(false)
  })

  it('does not offer retry on a cluster that is not Failed, such as an unreachable one', () => {
    expect(canRetryCluster(running, cluster('Timeout', 'Pending'))).toBe(false)
    expect(canRetryCluster(running, { name: 'a', phase: 'Degraded', retryPending: false })).toBe(
      false,
    )
  })

  it('does not offer retry on a paused suite', () => {
    expect(canRetryCluster({ paused: true }, cluster('Timeout'))).toBe(false)
  })
})

describe('versionDrift', () => {
  it('lists the clusters whose deployed version is not the target', () => {
    const d = detail()
    d.clusters![0].services![0].version = '0.2.0'
    d.clusters![1].services![0].version = '0.1.0'
    const m = buildSuiteMatrix(d)
    expect(versionDrift(m, 'postgres', '0.2.0')).toEqual([{ cluster: 'ccs300', version: '0.1.0' }])
    expect(versionDrift(m, 'telemetry-gateway', '0.2.0')).toEqual([])
  })
})

describe('addonHealthView', () => {
  it('maps the probe result to a label and tag', () => {
    expect(addonHealthView(undefined)).toEqual({ label: '-', tag: 'info' })
    expect(addonHealthView({ status: 'True', reason: 'Healthy' })).toEqual({
      label: 'Healthy',
      tag: 'success',
    })
    expect(addonHealthView({ status: 'False', reason: 'HealthCheckFailed' })).toEqual({
      label: 'HealthCheckFailed',
      tag: 'danger',
    })
    expect(addonHealthView({ status: 'Unknown', reason: 'ClusterUnreachable' })).toEqual({
      label: 'ClusterUnreachable',
      tag: 'info',
    })
  })
})

describe('formatLabelSelector', () => {
  it('formats a label selector', () => {
    expect(formatLabelSelector(undefined)).toBe('-')
    expect(
      formatLabelSelector({
        matchLabels: { tier: 'prod' },
        matchExpressions: [{ key: 'region', operator: 'In', values: ['us', 'eu'] }],
      }),
    ).toBe('tier=prod, region In (us, eu)')
  })
})

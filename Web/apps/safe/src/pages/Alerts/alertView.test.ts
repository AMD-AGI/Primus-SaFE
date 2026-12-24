import { describe, expect, it } from 'vitest'
import {
  filterFromQuery,
  newSilenceForm,
  silenceMatchersOf,
  silenceSpecOf,
  unavailableText,
  workloadRoute,
} from './alertView'

const NOW = new Date('2026-12-10T12:00:00Z')

describe('filterFromQuery', () => {
  it('reads every filter of the query', () => {
    expect(
      filterFromQuery(
        {
          cluster: 'ccs300',
          state: 'firing',
          severity: 'critical,warning',
          silenced: 'false',
          rule: 'gpu-hang',
          node: 'gpu942b',
          workloadId: 'csl-z66vd',
          workspace: 'ws-a',
          silence: 'maint',
          window: '24h',
        },
        NOW,
      ),
    ).toEqual({
      cluster: 'ccs300',
      state: 'firing',
      severity: 'critical,warning',
      silenced: false,
      rule: 'gpu-hang',
      node: 'gpu942b',
      workloadId: 'csl-z66vd',
      workspace: 'ws-a',
      silence: 'maint',
      since: '2026-12-09T12:00:00.000Z',
      until: '2026-12-10T12:00:00.000Z',
    })
  })

  it('reads the last 7 days when the query names no window', () => {
    expect(filterFromQuery({}, NOW).since).toBe('2026-12-03T12:00:00.000Z')
  })

  // A hand-edited link must still open the list rather than a 400.
  it('drops the values the interface would refuse', () => {
    const f = filterFromQuery(
      { state: 'pending', severity: 'major,info', silenced: 'yes', window: '90d', cluster: '' },
      NOW,
    )
    expect(f).toMatchObject({
      state: undefined,
      severity: 'info',
      silenced: undefined,
      cluster: undefined,
      since: '2026-12-03T12:00:00.000Z',
    })
  })
})

describe('workloadRoute', () => {
  it('opens the detail page of the workload kind', () => {
    expect(workloadRoute('PyTorchJob', 'csl-z66vd')).toEqual({
      path: '/training/detail',
      query: { id: 'csl-z66vd' },
    })
  })

  it('has no page for an unknown kind, nor for a workload SaFE does not know', () => {
    expect(workloadRoute('CronJob', 'csl-z66vd')).toBeUndefined()
    expect(workloadRoute(undefined, undefined)).toBeUndefined()
  })
})

describe('silenceMatchersOf', () => {
  // Silences are matched by name and cluster too, so without them the silence made from an alert
  // would also hold back an alert with the same labels in another cluster.
  it('matches the labels, the name and the cluster of the alert', () => {
    const alert = { rule: 'gpu-hang', cluster: 'ccs300', labels: { node: 'gpu942b' } }

    expect(silenceMatchersOf(alert)).toEqual([
      { name: 'node', value: 'gpu942b', isRegex: false },
      { name: 'alertname', value: 'gpu-hang', isRegex: false },
      { name: 'cluster', value: 'ccs300', isRegex: false },
    ])
  })

  // The server matches `cluster` against the SaFE cluster's name, so a silence matching the
  // alert's own cluster label there would hold back nothing.
  it('matches a cluster label of the alert that differs from its cluster as exported_cluster', () => {
    const alert = { rule: 'gpu-hang', cluster: 'ccs300', labels: { cluster: 'edge-1' } }

    expect(silenceMatchersOf(alert)).toEqual([
      { name: 'cluster', value: 'ccs300', isRegex: false },
      { name: 'alertname', value: 'gpu-hang', isRegex: false },
      { name: 'exported_cluster', value: 'edge-1', isRegex: false },
    ])
    expect(
      silenceMatchersOf({ ...alert, labels: { cluster: 'ccs300' } }).map((m) => m.name),
    ).not.toContain('exported_cluster')
  })
})

describe('silence form', () => {
  // The interface has no update: a silence changes by ending it and creating one from it.
  it('copies the matchers and comment of the silence it is made from', () => {
    const from = {
      matchers: [{ name: 'node', value: 'gpu94.*', isRegex: true }],
      comment: 'maintenance',
    }
    const form = newSilenceForm(from, NOW)
    form.matchers[0].value = 'gpu942b'

    expect(from.matchers[0].value).toBe('gpu94.*')
    expect(form).toMatchObject({ name: '', comment: 'maintenance' })
  })

  it('sends a two-hour silence from now in UTC', () => {
    const form = newSilenceForm(undefined, NOW)
    Object.assign(form, { name: ' maint ', comment: ' gpu swap ' })
    form.matchers[0].value = 'gpu-hang'

    expect(silenceSpecOf(form)).toEqual({
      name: 'maint',
      matchers: [{ name: 'alertname', value: 'gpu-hang', isRegex: false }],
      startsAt: '2026-12-10T12:00:00.000Z',
      endsAt: '2026-12-10T14:00:00.000Z',
      comment: 'gpu swap',
    })
  })
})

describe('unavailableText', () => {
  it('says why each cluster could not be read', () => {
    expect(
      unavailableText([
        { cluster: 'crusoe', errorCode: 'Primus.00053' },
        { cluster: 'ccs300', errorCode: 'Primus.00052', store: 'dataplane-api' },
      ]),
    ).toBe('crusoe (data plane busy), ccs300 (data unavailable)')
  })
})

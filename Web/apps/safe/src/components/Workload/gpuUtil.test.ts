import { describe, expect, it } from 'vitest'
import { formatUtilPct, toUtilSeries } from './gpuUtil'

describe('formatUtilPct', () => {
  it('reads every value as a percentage, also one below 1', () => {
    expect(formatUtilPct(0)).toBe('0.0%')
    expect(formatUtilPct(0.5)).toBe('0.5%')
    expect(formatUtilPct(37.26)).toBe('37.3%')
    expect(formatUtilPct(-1)).toBe('-')
    expect(formatUtilPct(null)).toBe('-')
  })
})

describe('toUtilSeries', () => {
  it('labels each hour in local time and keeps an hour without data as a gap', () => {
    const hour = '2026-12-16T03:00:00Z'
    const local = new Date(hour)
    const two = (n: number) => String(n).padStart(2, '0')
    const day = `${two(local.getMonth() + 1)}-${two(local.getDate())}`
    const label = `${day} ${two(local.getHours())}:${two(local.getMinutes())}`

    const series = toUtilSeries([
      { stat_hour: hour, avg_utilization: 0.4567 },
      { stat_hour: '2026-12-16T02:00:00Z', avg_utilization: null },
      { stat_hour: '2026-12-16T01:00:00Z', avg_utilization: 81.239 },
    ])

    expect(series.x[0]).toBe(label)
    expect(series.avg).toEqual([0.4567, null, 81.239])
  })
})

import dayjs from 'dayjs'
import utc from 'dayjs/plugin/utc'
import type { GpuHourlyStat } from '@/services/workload/type'

dayjs.extend(utc)

/** The workload whose GPU utilization is charted. */
export interface GpuUtilWorkload {
  clusterId: string
  workspaceId: string
  workloadId: string
}

/** The chart's series: the hours as local time labels, and each hour's average in percent. */
export interface GpuUtilSeries {
  x: string[]
  avg: (number | null)[]
}

/** The utilization cell of a workload list, from a value in percent: one decimal, or a dash without one. */
export const formatUtilPct = (v: number | null | undefined): string =>
  v == null ? '-' : `${v.toFixed(1)}%`

/** The chart's series of the hourly statistics, in the order given; an hour without a sample is a gap. */
export const toUtilSeries = (rows: GpuHourlyStat[]): GpuUtilSeries => ({
  x: rows.map((r) => dayjs.utc(r.stat_hour).local().format('MM-DD HH:mm')),
  avg: rows.map((r) => r.avg_utilization),
})

import dayjs from 'dayjs'
import utc from 'dayjs/plugin/utc'

dayjs.extend(utc)

/** The workload whose GPU utilization is charted. */
export interface GpuUtilWorkload {
  clusterId: string
  workspaceId: string
  workloadId: string
}

/** One hour of a workload's hourly GPU statistics. */
export interface GpuHourlyStat {
  stat_hour: string
  avg_utilization?: number | null
}

/** The chart's series: the hours as local time labels, and each hour's average in percent. */
export interface GpuUtilSeries {
  x: string[]
  avg: (number | null)[]
}

// The unit is guessed: a value up to 1 is read as a fraction, anything above as a percentage.
const toPct = (v: number) => (v > 1 ? v : v * 100)

/** The utilization cell of a workload list: one decimal, or a dash when there is no value. */
export const formatUtilPct = (v: number | null | undefined): string =>
  v == null ? '-' : `${toPct(v).toFixed(1)}%`

/** The chart's series of the hourly statistics, in the order given; an hour without data is null. */
export const toUtilSeries = (rows: GpuHourlyStat[]): GpuUtilSeries => ({
  x: rows.map((r) => dayjs.utc(r.stat_hour).local().format('MM-DD HH:mm')),
  avg: rows.map((r) => (r.avg_utilization == null ? null : +toPct(r.avg_utilization).toFixed(2))),
})

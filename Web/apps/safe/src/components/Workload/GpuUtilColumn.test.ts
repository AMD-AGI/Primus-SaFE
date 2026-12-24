// @vitest-environment jsdom
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElTable } from 'element-plus'
import { h } from 'vue'
import { expect, it, vi } from 'vitest'
import { getWorkloadGpuHourlyStats } from '@/services/workload'
import GpuUtilColumn from './GpuUtilColumn.vue'

vi.mock('@/services/workload', () => ({ getWorkloadGpuHourlyStats: vi.fn() }))
const draw = vi.fn()
vi.mock('echarts/core', () => ({
  use: vi.fn(),
  init: () => ({ setOption: draw, resize: vi.fn(), dispose: vi.fn() }),
}))

const row = { clusterId: 'c1', workspaceId: 'team-a', workloadId: 'train-1', avgGpuUsage: -1 }
const hour = '2026-12-24T02:00:00Z'

it.each([
  { name: 'a real zero', rows: [{ stat_hour: hour, avg_utilization: 0 }], empty: false },
  { name: 'a missing sample', rows: [{ stat_hour: hour, avg_utilization: null }], empty: true },
  { name: 'no hours', rows: [], empty: true },
])('opens the chart without a 3h average and handles $name', async ({ rows, empty }) => {
  const read = vi.mocked(getWorkloadGpuHourlyStats).mockReset().mockResolvedValue(rows)
  draw.mockClear()
  const table = mount(ElTable, {
    props: { data: [row] },
    slots: { default: () => h(GpuUtilColumn) },
    global: { plugins: [ElementPlus] },
  })
  try {
    await flushPromises()
    expect(read).not.toHaveBeenCalled()
    await table.get('button').trigger('click')
    await flushPromises()
    expect(read).toHaveBeenCalledWith(
      row.clusterId,
      expect.objectContaining({ namespace: row.workspaceId, workload_name: row.workloadId }),
    )
    expect(draw).toHaveBeenCalledTimes(empty ? 0 : 1)
    expect(document.body.textContent?.includes('No GPU utilization data')).toBe(empty)
  } finally {
    table.unmount()
  }
})

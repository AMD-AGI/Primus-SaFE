<template>
  <el-table-column prop="avgGpuUsage" label="Avg GPU Utilization(3h)" min-width="170">
    <template #default="{ row }">
      <el-tooltip content="View 24h GPU utilization" placement="top">
        <el-button
          link
          type="primary"
          :icon="TrendCharts"
          :aria-label="`View 24h GPU utilization for ${row.workloadId}`"
          @click="viewChart(row)"
        >
          {{ formatUtilPct(row.avgGpuUsage) }}
        </el-button>
      </el-tooltip>
    </template>
  </el-table-column>

  <GpuUtilDialog v-model:visible="visible" :workload="workload" />
</template>

<script setup lang="ts">
import { ref, shallowRef } from 'vue'
import { TrendCharts } from '@element-plus/icons-vue'
import GpuUtilDialog from './GpuUtilDialog.vue'
import { formatUtilPct, type GpuUtilWorkload } from './gpuUtil'

const visible = ref(false)
const workload = shallowRef<GpuUtilWorkload>()

const viewChart = (row: GpuUtilWorkload) => {
  workload.value = row
  visible.value = true
}
</script>

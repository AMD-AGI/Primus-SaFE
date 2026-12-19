<template>
  <el-table :data="rows" empty-text="No notifications sent">
    <el-table-column label="Time" width="170">
      <template #default="{ row }">{{ formatTimeStr(row.time) }}</template>
    </el-table-column>
    <slot />
    <el-table-column label="Channel" prop="channel" min-width="140" />
    <el-table-column label="Recipient" min-width="160">
      <template #default="{ row }">{{ row.recipient || '-' }}</template>
    </el-table-column>
    <el-table-column label="For" width="100">
      <template #default="{ row }">{{ row.kind === 'test' ? 'test' : row.state }}</template>
    </el-table-column>
    <el-table-column label="Status" width="110">
      <template #default="{ row }">
        <el-tag
          :type="DELIVERY_STATUS_TAG[row.status as DeliveryStatus]"
          effect="plain"
          size="small"
        >
          {{ row.status }}
        </el-tag>
      </template>
    </el-table-column>
    <el-table-column label="Merged" min-width="190">
      <template #default="{ row }">
        <template v-if="row.mergedInto">
          into
          <el-link
            v-route="{ name: 'AlertDetail', params: { id: row.mergedInto } }"
            type="primary"
            class="font-mono"
          >
            {{ row.mergedInto }}
          </el-link>
        </template>
        <template v-else-if="row.mergedAlerts?.length > 1">
          +{{ row.mergedAlerts.length - 1 }} alerts
        </template>
        <template v-else>-</template>
      </template>
    </el-table-column>
    <el-table-column label="HTTP Code" width="100">
      <template #default="{ row }">{{ row.statusCode || '-' }}</template>
    </el-table-column>
    <el-table-column label="Attempts" prop="attempts" width="90" align="right" />
    <el-table-column label="Error" min-width="200" show-overflow-tooltip>
      <template #default="{ row }">{{ row.error || '-' }}</template>
    </el-table-column>
  </el-table>
</template>

<script setup lang="ts">
import type { DeliveryItem, DeliveryStatus } from '@/services/alert/type'
import { formatTimeStr } from '@/utils'
import { DELIVERY_STATUS_TAG } from '../alertView'

defineProps<{ rows: DeliveryItem[] }>()
</script>

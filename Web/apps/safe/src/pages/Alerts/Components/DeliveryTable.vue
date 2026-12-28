<template>
  <el-table :data="rows" empty-text="No notifications sent">
    <el-table-column label="Time" width="184">
      <template #default="{ row }">{{ formatTimeStr(row.time) }}</template>
    </el-table-column>
    <slot />
    <el-table-column
      label="Channel"
      prop="channel"
      min-width="168"
      column-key="channel"
      :filters="channelFilters"
      :filtered-value="filters?.channel ? [filters.channel] : []"
      :filter-multiple="false"
    />
    <el-table-column
      label="Type"
      width="108"
      column-key="kind"
      :filters="filters && kindFilters"
      :filtered-value="filters?.kind ? [filters.kind] : []"
      :filter-multiple="false"
    >
      <template #default="{ row }">
        <template v-if="row.kind === 'alert'">
          Alert
          <div class="fs-body safe-muted">{{ row.state }}</div>
        </template>
        <template v-else>{{ KIND_LABEL[row.kind as DeliveryKind] }}</template>
      </template>
    </el-table-column>
    <el-table-column
      label="Status"
      width="110"
      column-key="status"
      :filters="filters && statusFilters"
      :filtered-value="filters?.status ? [filters.status] : []"
      :filter-multiple="false"
    >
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
    <el-table-column label="Merged" min-width="228">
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
    <el-table-column label="Recipient" min-width="160">
      <template #default="{ row }">{{ row.recipient || '-' }}</template>
    </el-table-column>
    <el-table-column label="HTTP Code" width="116">
      <template #default="{ row }">{{ row.statusCode || '-' }}</template>
    </el-table-column>
    <el-table-column label="Attempts" prop="attempts" width="104" align="right" />
    <el-table-column label="Error" min-width="200" show-overflow-tooltip>
      <template #default="{ row }">{{ row.error || '-' }}</template>
    </el-table-column>
  </el-table>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type {
  DeliveryItem,
  DeliveryKind,
  DeliveryQuery,
  DeliveryStatus,
} from '@/services/alert/type'
import { formatTimeStr } from '@/utils'
import { DELIVERY_STATUS_TAG } from '../alertView'

const props = defineProps<{
  rows: DeliveryItem[]
  filters?: DeliveryQuery
  channels?: string[]
}>()

const channelFilters = computed(() => props.channels?.map((value) => ({ text: value, value })))
const KIND_LABEL: Record<DeliveryKind, string> = {
  alert: 'Alert',
  test: 'Test',
  fault: 'Isolation limit',
}
const kindFilters = Object.entries(KIND_LABEL).map(([value, text]) => ({ text, value }))
const statusFilters = Object.keys(DELIVERY_STATUS_TAG).map((value) => ({ text: value, value }))
</script>

<template>
  <AlertTableLayout
    v-model:page="page"
    v-model:page-size="pageSize"
    :total="totalCount"
    @current-change="load"
    @size-change="reload"
  >
    <template #toolbar>
      <el-select v-model="timeWindow" aria-label="Time range" class="w-40" @change="reload">
        <el-option v-for="(label, w) in WINDOW_LABEL" :key="w" :label="label" :value="w" />
      </el-select>
      <el-button class="ml-auto" :icon="Refresh" @click="load">Refresh</el-button>
    </template>

    <DeliveryTable
      v-loading="loading"
      :element-loading-text="$loadingText"
      :rows="rows"
      :filters="query"
      :channels="channels"
      height="100%"
      size="large"
      @filter-change="handleFilterChange"
    >
      <el-table-column label="Alert" min-width="228">
        <template #default="{ row }">
          <el-link
            v-if="row.alertId"
            v-route="{ name: 'AlertDetail', params: { id: row.alertId } }"
            type="primary"
            class="font-mono"
          >
            {{ row.alertId }}
          </el-link>
          <el-link v-else-if="row.faultId" v-route="faultRoute(row.faultId)" type="primary">
            Open the fault
          </el-link>
          <span v-else>-</span>
        </template>
      </el-table-column>
    </DeliveryTable>
  </AlertTableLayout>
</template>

<script lang="ts" setup>
import { onMounted, reactive, ref } from 'vue'
import { Refresh } from '@element-plus/icons-vue'
import { faultRoute } from '@/pages/Fault/faultView'
import { listChannels, listDeliveries } from '@/services/alert'
import type {
  DeliveryItem,
  DeliveryKind,
  DeliveryQuery,
  DeliveryStatus,
} from '@/services/alert/type'
import AlertTableLayout from './Components/AlertTableLayout.vue'
import DeliveryTable from './Components/DeliveryTable.vue'
import { DEFAULT_WINDOW, WINDOW_LABEL, windowRange, type AlertWindow } from './alertView'

const query = reactive<DeliveryQuery>({})
const timeWindow = ref<AlertWindow>(DEFAULT_WINDOW)
const channels = ref<string[]>([])
const rows = ref<DeliveryItem[]>([])
const totalCount = ref(0)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)

let seq = 0
async function load() {
  const id = ++seq
  loading.value = true
  try {
    const res = await listDeliveries({
      ...query,
      ...windowRange(timeWindow.value),
      limit: pageSize.value,
      offset: (page.value - 1) * pageSize.value,
    })
    if (id !== seq) return
    rows.value = res.items ?? []
    totalCount.value = res.totalCount
  } finally {
    if (id === seq) loading.value = false
  }
}

function reload() {
  page.value = 1
  load()
}

function handleFilterChange(filters: {
  channel?: string[]
  status?: DeliveryStatus[]
  kind?: DeliveryKind[]
}) {
  if (filters.channel) query.channel = filters.channel[0]
  if (filters.status) query.status = filters.status[0]
  if (filters.kind) query.kind = filters.kind[0]
  reload()
}

onMounted(async () => {
  load()
  channels.value = ((await listChannels({ limit: 500 })).items ?? []).map((c) => c.name)
})

defineOptions({
  name: 'AlertDeliveriesPage',
})
</script>

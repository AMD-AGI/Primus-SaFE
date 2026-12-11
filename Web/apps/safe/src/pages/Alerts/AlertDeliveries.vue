<template>
  <div class="flex flex-wrap items-center gap-3">
    <el-select
      v-model="query.channel"
      placeholder="All channels"
      clearable
      filterable
      class="w-48"
      @change="reload"
    >
      <el-option v-for="c in channels" :key="c" :label="c" :value="c" />
    </el-select>
    <el-select
      v-model="query.status"
      placeholder="All statuses"
      clearable
      class="w-40"
      @change="reload"
    >
      <el-option label="sent" value="sent" />
      <el-option label="failed" value="failed" />
      <el-option label="pending" value="pending" />
    </el-select>
    <el-select
      v-model="query.kind"
      placeholder="Alerts and tests"
      clearable
      class="w-40"
      @change="reload"
    >
      <el-option label="Alerts" value="alert" />
      <el-option label="Tests" value="test" />
    </el-select>
    <el-select v-model="query.window" class="w-40" @change="reload">
      <el-option v-for="(label, w) in WINDOW_LABEL" :key="w" :label="label" :value="w" />
    </el-select>
    <el-button class="ml-auto" :icon="Refresh" @click="load">Refresh</el-button>
  </div>

  <el-card class="mt-4 safe-card" shadow="never">
    <DeliveryTable v-loading="loading" :element-loading-text="$loadingText" :rows="rows">
      <el-table-column label="Alert" min-width="200">
        <template #default="{ row }">
          <el-link
            v-if="row.alertId"
            v-route="{ name: 'AlertDetail', params: { id: row.alertId } }"
            type="primary"
            class="font-mono"
          >
            {{ row.alertId }}
          </el-link>
          <span v-else>-</span>
        </template>
      </el-table-column>
    </DeliveryTable>
    <el-pagination
      v-model:current-page="page"
      v-model:page-size="pageSize"
      class="mt-4 justify-end"
      :page-sizes="[20, 50, 100]"
      :total="totalCount"
      layout="total, sizes, prev, pager, next"
      @current-change="load"
      @size-change="reload"
    />
  </el-card>
</template>

<script lang="ts" setup>
import { onMounted, reactive, ref } from 'vue'
import { Refresh } from '@element-plus/icons-vue'
import { listChannels, listDeliveries } from '@/services/alert'
import type { DeliveryItem, DeliveryKind, DeliveryStatus } from '@/services/alert/type'
import DeliveryTable from './Components/DeliveryTable.vue'
import { DEFAULT_WINDOW, WINDOW_LABEL, windowRange, type AlertWindow } from './alertView'

const query = reactive<{
  channel: string
  status: DeliveryStatus | ''
  kind: DeliveryKind | ''
  window: AlertWindow
}>({ channel: '', status: '', kind: '', window: DEFAULT_WINDOW })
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
      channel: query.channel || undefined,
      status: query.status || undefined,
      kind: query.kind || undefined,
      ...windowRange(query.window),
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

onMounted(async () => {
  load()
  channels.value = ((await listChannels({ limit: 500 })).items ?? []).map((c) => c.name)
})

defineOptions({
  name: 'AlertDeliveriesPage',
})
</script>

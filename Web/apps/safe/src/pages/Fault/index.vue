<template>
  <div>
    <el-text class="block textx-18 font-500" tag="b">Faults</el-text>
  </div>
  <el-row class="m-t-4" :gutter="20">
    <el-col :span="6">
      <el-input
        v-model="searchParams.nodeId"
        style="width: 100%"
        size="default"
        placeholder="Node ID"
        clearable
        @keyup.enter="onSearch({ resetPage: true })"
        @clear="onSearch({ resetPage: true })"
      />
    </el-col>
    <el-col :span="6">
      <el-input
        v-model="searchParams.monitorId"
        style="width: 100%"
        size="default"
        placeholder="Error Id"
        clearable
        @keyup.enter="onSearch({ resetPage: true })"
        @clear="onSearch({ resetPage: true })"
      />
    </el-col>
    <el-col :span="6">
      <el-space>
        <el-checkbox
          v-model="searchParams.onlyOpen"
          label="Only Open"
          size="large"
          @change="onSearch({ resetPage: true })"
        />
        <el-button
          :icon="Search"
          size="default"
          type="primary"
          @click="onSearch({ resetPage: true })"
        ></el-button>
        <el-tooltip content="Reset filters" placement="top">
          <el-button :icon="ResetIcon" size="default" @click="resetFilters" />
        </el-tooltip>
        <el-tooltip content="Refresh" placement="top">
          <el-button
            :icon="Refresh"
            size="default"
            @click="onSearch({ resetPage: false })"
          ></el-button>
        </el-tooltip>
      </el-space>
    </el-col>
  </el-row>

  <el-card class="mt-6 safe-card" shadow="never">
    <el-table
      ref="tableRef"
      height="calc(100vh / var(--zoom) - 245px)"
      :data="tableData"
      size="large"
      border
      class="m-t-2"
      v-loading="loading"
      :element-loading-text="$loadingText"
      @sort-change="onSortChange"
      @filter-change="onFilterChange"
      :span-method="objectSpanMethod"
      :default-sort="{ prop: 'nodeId', order: 'descending' }"
      :sort-orders="['descending', 'ascending']"
    >
      <el-table-column prop="nodeId" label="Node" width="320" fixed="left" sortable="custom">
        <template #default="{ row }">
          <el-link v-if="row.nodeId" type="primary" @click="router.push(nodeRoute(row.nodeId))">
            {{ row.nodeId }}
          </el-link>
          <template v-else>-</template>
        </template>
      </el-table-column>
      <el-table-column prop="monitorId" label="Error ID" min-width="200">
        <template #default="{ row }">
          <el-link type="primary" @click="openFault(row.id)">{{ row.monitorId || row.id }}</el-link>
          <el-tooltip
            :disabled="!row.message"
            :content="row.message"
            placement="top-start"
            popper-class="max-w-120 whitespace-pre-wrap leading-normal"
          >
            <div class="truncate cursor-default text-[12px] text-[var(--el-text-color-secondary)]">
              {{ row.message }}
            </div>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column
        label="Source"
        width="130"
        column-key="source"
        :filters="SOURCE_FILTERS"
        :filtered-value="headerFilters.source"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <template v-if="row.source === 'alert'">
            <el-link type="primary" @click="openRuleAlerts(row.rule)">{{ row.rule }}</el-link>
            <span class="ml-1 text-[12px] text-[var(--el-text-color-secondary)]">
              {{ row.alertCount }} alerts
            </span>
          </template>
          <template v-else-if="row.source === 'condition'">Node check</template>
          <template v-else>-</template>
        </template>
      </el-table-column>
      <el-table-column
        label="Severity"
        width="105"
        column-key="severity"
        :filters="SEVERITY_FILTERS"
        :filtered-value="headerFilters.severity"
      >
        <template #default="{ row }">
          <el-tag
            v-if="row.severity"
            :type="SEVERITY_TAG[row.severity as AlertSeverity] ?? 'info'"
            size="small"
          >
            {{ row.severity }}
          </el-tag>
          <template v-else>-</template>
        </template>
      </el-table-column>
      <el-table-column
        label="State"
        width="115"
        column-key="state"
        :filters="STATE_FILTERS"
        :filtered-value="headerFilters.state"
      >
        <template #default="{ row }">
          <el-tag v-if="row.state" :type="STATE_TAG[row.state as FaultState]" size="small">
            {{ row.state }}
          </el-tag>
          <template v-else>-</template>
        </template>
      </el-table-column>
      <el-table-column label="Isolated" width="135">
        <template #default="{ row }">
          <el-tag v-if="isolationOf(row)?.needsAdmin" type="danger" effect="dark" size="small">
            {{ isolationOf(row)?.text }}
          </el-tag>
          <template v-else>{{ isolationOf(row)?.text ?? '-' }}</template>
        </template>
      </el-table-column>
      <el-table-column label="Created / Deleted" width="170">
        <template #default="{ row }">
          <div>{{ formatTimeStr(row.creationTime) }}</div>
          <div v-if="row.deletionTime" class="text-[12px] text-[var(--el-text-color-secondary)]">
            {{ formatTimeStr(row.deletionTime) }}
          </div>
        </template>
      </el-table-column>

      <el-table-column label="Actions" width="110" fixed="right">
        <template #default="{ row }">
          <el-tooltip content="Delete" placement="top">
            <el-button
              circle
              size="default"
              class="btn-danger-plain"
              :icon="Delete"
              @click="onDelete(row.id)"
            />
          </el-tooltip>
          <el-tooltip :content="canStop(row) ? 'Stop' : 'Has ended'" placement="top">
            <el-button
              circle
              size="default"
              class="btn-warning-plain"
              :icon="Close"
              @click="onStop(row.id)"
              :disabled="!canStop(row)"
            />
          </el-tooltip>
        </template>
      </el-table-column>
    </el-table>
    <el-pagination
      class="m-t-2"
      :current-page="pagination.page"
      :page-size="pagination.pageSize"
      :total="pagination.total"
      @current-change="handlePageChange"
      @size-change="handlePageSizeChange"
      layout="total, sizes, prev, pager, next"
      :page-sizes="[10, 20, 50, 100]"
    />
  </el-card>

  <FaultDrawer
    ref="drawerRef"
    v-model="drawer.visible"
    :fault-id="drawer.id"
    @stop="onStop"
    @closed="onDrawerClosed"
  />
</template>
<script lang="ts" setup>
import { ref, reactive, onMounted, h, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useClusterStore } from '@/stores/cluster'
import { Search, Refresh, Delete, Close } from '@element-plus/icons-vue'
import ResetIcon from '@/components/icons/ResetIcon.vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  getFaultsList,
  type FaultSource,
  type FaultState,
  type FaultsData,
  deleteFault,
  stopFault,
} from '@/services'
import type { AlertSeverity } from '@/services/alert/type'
import { formatTimeStr } from '@/utils'
import type { TableInstance, TableProps } from 'element-plus'
import { SEVERITY_FILTERS, SEVERITY_TAG, nodeRoute } from '@/pages/Alerts/alertView'
import FaultDrawer from './FaultDrawer.vue'
import { SOURCE_FILTERS, STATE_FILTERS, STATE_TAG, canStop, isolationOf } from './faultView'

const tableRef = ref<TableInstance>()
const drawerRef = ref<InstanceType<typeof FaultDrawer>>()

const route = useRoute()
const router = useRouter()
const clusterStore = useClusterStore()

/** The filters in the table headers; each column holds its selected values. */
const headerFilters = reactive<{ source: string[]; severity: string[]; state: string[] }>({
  source: [],
  severity: [],
  state: [],
})

const drawer = reactive({ visible: false, id: '' })

const initialSearchParams = {
  nodeId: '',
  monitorId: '',
  onlyOpen: true,
}
const searchParams = reactive({ ...initialSearchParams })
const sortState = reactive<{ sortBy?: string; order?: 'asc' | 'desc' }>({
  sortBy: 'node',
  order: 'desc',
})

const loading = ref(false)
const tableData = ref([] as FaultsData[])
const pagination = reactive({
  page: 1,
  pageSize: 20,
  total: 0,
})

const nodeSpans = ref<number[]>([])
function computeSpans(data: FaultsData[], key: keyof FaultsData) {
  const spans: number[] = new Array(data.length).fill(1)
  let i = 0
  while (i < data.length) {
    const cur = data[i]?.[key]
    let j = i + 1
    while (j < data.length && data[j]?.[key] === cur) j++
    const len = j - i
    spans[i] = len // First row of the group spans len rows
    for (let k = i + 1; k < j; k++) spans[k] = 0 // Other rows in the group are hidden
    i = j
  }
  return spans
}
watch(
  tableData,
  () => {
    nodeSpans.value = computeSpans(tableData.value, 'nodeId')
  },
  { deep: true },
)
const objectSpanMethod: TableProps<FaultsData>['spanMethod'] = ({ rowIndex, column }) => {
  if (column?.property !== 'nodeId') return { rowspan: 1, colspan: 1 }
  return { rowspan: nodeSpans.value[rowIndex] ?? 1, colspan: 1 }
}

const onSearch = async ({ resetPage }: { resetPage: boolean }) => {
  if (resetPage) pagination.page = 1
  try {
    loading.value = true
    if (!clusterStore.currentClusterId) return

    const res = await getFaultsList({
      offset: (pagination.page - 1) * pagination.pageSize,
      limit: pagination.pageSize,
      sortBy: sortState.sortBy,
      order: sortState.order,
      ...searchParams,
      source: (headerFilters.source[0] as FaultSource | undefined) || undefined,
      severity: headerFilters.severity.join(',') || undefined,
      state: headerFilters.state.join(',') || undefined,
    })
    tableData.value = res?.items || []
    pagination.total = res?.totalCount || 0
  } catch (err) {
    if (err instanceof Error) throw err
  } finally {
    loading.value = false
  }
}

const resetFilters = () => {
  Object.assign(searchParams, initialSearchParams)
  Object.assign(headerFilters, { source: [], severity: [], state: [] })
  tableRef.value?.clearFilter()
  onSearch({ resetPage: true })
}

const onFilterChange = (filters: Partial<Record<keyof typeof headerFilters, string[]>>) => {
  Object.assign(headerFilters, filters)
  onSearch({ resetPage: true })
}

const openFault = (id: string) => Object.assign(drawer, { visible: true, id })

/** A link may open the page on one fault; closing it leaves the list's own address. */
const onDrawerClosed = () => {
  if (!route.query.faultId) return
  const { faultId: _, ...query } = route.query
  router.replace({ query })
}

const openRuleAlerts = (rule: string) => router.push({ path: '/alerts', query: { rule } })

const handlePageChange = (newPage: number) => {
  pagination.page = newPage
  onSearch({ resetPage: false })
}

const handlePageSizeChange = (newSize: number) => {
  pagination.pageSize = newSize
  onSearch({ resetPage: true })
}

const onSortChange = (e: { prop: string; order: 'ascending' | 'descending' | null }) => {
  if (e.prop !== 'nodeId' || !e.order) {
    // Force reset to nodeId descending (keep UI and state in sync)
    sortState.sortBy = 'node'
    sortState.order = 'desc'
    tableRef.value?.sort?.('nodeId', 'descending')
  } else {
    sortState.sortBy = 'node'
    sortState.order = e.order === 'ascending' ? 'asc' : 'desc'
  }

  onSearch({ resetPage: true })
}

const onDelete = (id: string) => {
  const msg = h('span', null, [
    'Are you sure you want to delete fault: ',
    h('span', { style: 'color: var(--el-color-primary); font-weight: 600' }, id),
    ' ?',
  ])

  ElMessageBox.confirm(msg, 'Delete fault', {
    confirmButtonText: 'Delete',
    cancelButtonText: 'Cancel',
    type: 'warning',
  }).then(async () => {
    await deleteFault(id)
    ElMessage({
      type: 'success',
      message: 'Delete completed',
    })
    onSearch({ resetPage: false })
  })
}
const onStop = (id: string) => {
  const msg = h('span', null, [
    'Are you sure you want to stop fault: ',
    h('span', { style: 'color: var(--el-color-primary); font-weight: 600' }, id),
    ' ?',
  ])

  ElMessageBox.confirm(msg, 'Stop fault', {
    confirmButtonText: 'Stop',
    cancelButtonText: 'Cancel',
    type: 'warning',
  }).then(async () => {
    await stopFault(id)
    ElMessage({
      type: 'success',
      message: 'Stop completed',
    })
    onSearch({ resetPage: false })
    if (drawer.visible && drawer.id === id) drawerRef.value?.load()
  })
}

onMounted(() => {
  tableRef.value?.sort?.('nodeId', 'descending')
  onSearch({ resetPage: true })
  if (typeof route.query.faultId === 'string' && route.query.faultId) openFault(route.query.faultId)
})

defineOptions({
  name: 'faultPage',
})
</script>
<style scoped></style>

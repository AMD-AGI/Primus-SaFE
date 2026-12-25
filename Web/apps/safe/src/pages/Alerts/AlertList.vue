<template>
  <AlertTableLayout
    v-model:page="page"
    v-model:page-size="pageSize"
    :total="totalCount"
    @current-change="loadList"
    @size-change="onSizeChange"
  >
    <template #toolbar>
      <el-select
        :model-value="windowOf(route.query)"
        aria-label="Time range"
        class="w-40"
        @update:model-value="
          (v: AlertWindow) => setQuery({ window: v === DEFAULT_WINDOW ? undefined : v })
        "
      >
        <el-option v-for="(label, w) in WINDOW_LABEL" :key="w" :label="label" :value="w" />
      </el-select>
      <div class="flex items-center gap-5 fs-label">
        <el-tooltip
          v-for="{ text, value } in stateFilters"
          :key="value"
          :disabled="!summary"
          :content="summary ? breakdown(summary[value]) : ''"
          placement="top"
        >
          <span class="inline-flex cursor-help items-center gap-1.5" tabindex="0">
            {{ text }}
            <el-text :type="STATE_TAG[value]" class="fs-subtitle font-semibold">
              {{ summary ? total(summary[value]) : '-' }}
            </el-text>
          </span>
        </el-tooltip>
        <span class="inline-flex items-center gap-1.5">
          Silenced
          <span class="fs-subtitle font-semibold">{{ summary?.silenced ?? '-' }}</span>
        </span>
      </div>
      <el-tag
        v-for="s in scopes"
        :key="s.key"
        closable
        effect="plain"
        @close="setQuery({ [s.key]: undefined })"
      >
        {{ s.label }}: {{ s.value }}
      </el-tag>
      <el-button class="ml-auto" :icon="Refresh" @click="reload">Refresh</el-button>
    </template>

    <template #notices>
      <el-alert
        v-if="unavailable.length"
        class="shrink-0"
        type="warning"
        show-icon
        :closable="false"
        :title="`Alerts of ${unavailableText(unavailable)} are not shown.`"
      />
      <el-alert
        v-if="truncated.length"
        class="shrink-0"
        type="warning"
        show-icon
        :closable="false"
        :title="`Alerts of ${truncated.join(', ')} were read only in part: only the newest are listed and counted.`"
      />
    </template>

    <el-table
      :data="rows"
      height="100%"
      size="large"
      v-loading="loading"
      :element-loading-text="$loadingText"
      row-class-name="cursor-pointer"
      @row-click="openAlert"
      @filter-change="handleFilterChange"
    >
      <el-table-column label="Alert" min-width="240">
        <template #default="{ row }">
          <div class="fs-label font-semibold text-[var(--safe-text)]">{{ row.name }}</div>
          <el-text v-if="row.summary" class="mt-1 fs-body safe-muted align-top" :line-clamp="3">
            {{ row.summary }}
          </el-text>
        </template>
      </el-table-column>
      <el-table-column
        label="Subject / Cluster"
        min-width="176"
        column-key="cluster"
        :filters="clusterFilters"
        :filtered-value="filter.cluster ? [filter.cluster] : []"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <AlertSubjectLink :subject="row.subject" />
          <div class="fs-body safe-muted">
            {{ row.subject.kind }}
            <span v-if="row.subject.name !== row.cluster"> · {{ row.cluster }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column
        label="State"
        column-key="state"
        width="104"
        :filters="stateFilters"
        :filtered-value="filter.state ? [filter.state] : []"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <el-tag :type="STATE_TAG[row.state as AlertState]" effect="plain" size="small">
            {{ row.state }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column
        label="Severity"
        column-key="severity"
        width="112"
        :filters="SEVERITY_FILTERS"
        :filtered-value="severitiesOf(route.query)"
        :filter-multiple="true"
      >
        <template #default="{ row }">
          <el-tag :type="SEVERITY_TAG[row.severity as AlertSeverity] ?? 'info'" size="small">
            {{ row.severity }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column
        label="Silenced"
        column-key="silenced"
        width="112"
        :filters="silencedFilters"
        :filtered-value="filter.silenced === undefined ? [] : [String(filter.silenced)]"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <el-tooltip v-if="row.silenced" :content="row.silences.join(', ')" placement="top">
            <el-tag type="info" effect="plain" size="small">Yes</el-tag>
          </el-tooltip>
          <span v-else class="safe-muted">No</span>
        </template>
      </el-table-column>
      <el-table-column label="Started / Last Seen" width="184">
        <template #default="{ row }">
          <div>{{ formatTimeStr(row.startsAt) }}</div>
          <div class="fs-body safe-muted">{{ formatTimeStr(row.lastSeenAt) }}</div>
        </template>
      </el-table-column>
      <el-table-column label="Count" prop="count" width="80" align="right" fixed="right" />
    </el-table>
  </AlertTableLayout>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Refresh } from '@element-plus/icons-vue'
import { getAlertSummary, listAlerts } from '@/services/alert'
import type {
  AlertItem,
  AlertSeverity,
  AlertState,
  AlertSummary,
  SeverityCounts,
  UnavailableCluster,
} from '@/services/alert/type'
import { useClusterStore } from '@/stores/cluster'
import { formatTimeStr } from '@/utils'
import AlertSubjectLink from './Components/AlertSubjectLink.vue'
import AlertTableLayout from './Components/AlertTableLayout.vue'
import {
  DEFAULT_WINDOW,
  SCOPE_FILTERS,
  SEVERITIES,
  SEVERITY_FILTERS,
  SEVERITY_TAG,
  STATE_TAG,
  WINDOW_LABEL,
  filterFromQuery,
  severitiesOf,
  unavailableText,
  windowOf,
  type AlertWindow,
  type ScopeKey,
} from './alertView'

const route = useRoute()
const router = useRouter()
const clusterStore = useClusterStore()

const clusterFilters = computed(() =>
  clusterStore.items.map(({ clusterId }) => ({ text: clusterId, value: clusterId })),
)
const stateFilters: { text: string; value: AlertState }[] = [
  { text: 'Firing', value: 'firing' },
  { text: 'Resolved', value: 'resolved' },
]
const silencedFilters = [
  { text: 'Yes', value: 'true' },
  { text: 'No', value: 'false' },
]

const filter = computed(() => filterFromQuery(route.query))
const scopes = computed(() =>
  (Object.keys(SCOPE_FILTERS) as ScopeKey[])
    .filter((key) => filter.value[key])
    .map((key) => ({ key, label: SCOPE_FILTERS[key], value: filter.value[key] })),
)

const setQuery = (patch: Record<string, string | undefined>) =>
  router.replace({ query: { ...route.query, ...patch } })

function handleFilterChange(changes: Record<string, string[]>) {
  const patch: Record<string, string | undefined> = {}
  for (const [key, values] of Object.entries(changes)) {
    patch[key] = values.join(',') || undefined
  }
  setQuery(patch)
}

const openAlert = (row: AlertItem) =>
  router.push({
    name: 'AlertDetail',
    params: { id: row.id },
    query: { window: windowOf(route.query) },
  })

const rows = ref<AlertItem[]>([])
const totalCount = ref(0)
const unavailable = ref<UnavailableCluster[]>([])
const truncated = ref<string[]>([])
const summary = ref<AlertSummary | null>(null)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)

const total = (c: SeverityCounts) => c.critical + c.warning + c.info + c.other
const breakdown = (c: SeverityCounts) =>
  [...SEVERITIES.map((s) => `${s} ${c[s]}`), ...(c.other ? [`other ${c.other}`] : [])].join(' · ')

// Responses of an older request must not overwrite a newer one.
const seq = { list: 0, summary: 0 }

async function loadList() {
  const id = ++seq.list
  loading.value = true
  try {
    const res = await listAlerts({
      ...filterFromQuery(route.query),
      limit: pageSize.value,
      offset: (page.value - 1) * pageSize.value,
    })
    if (id !== seq.list) return
    rows.value = res.items ?? []
    totalCount.value = res.totalCount
    unavailable.value = res.unavailableClusters ?? []
    truncated.value = res.truncatedClusters ?? []
  } finally {
    if (id === seq.list) loading.value = false
  }
}

async function loadSummary() {
  const id = ++seq.summary
  try {
    const res = await getAlertSummary(filterFromQuery(route.query))
    if (id === seq.summary) summary.value = res
  } catch {
    if (id === seq.summary) summary.value = null
  }
}

function reload() {
  page.value = 1
  loadList()
  loadSummary()
}

const onSizeChange = () => {
  page.value = 1
  loadList()
}

watch(
  () => route.query,
  () => {
    if (route.name === 'Alerts') reload()
  },
)
onMounted(reload)

defineOptions({
  name: 'AlertListPage',
})
</script>

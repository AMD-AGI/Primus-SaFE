<template>
  <div class="grid grid-cols-3 gap-4">
    <StatCard
      label="Firing"
      :value="summary ? total(summary.firing) : '-'"
      :caption="summary ? breakdown(summary.firing) : undefined"
    />
    <StatCard
      label="Resolved"
      :value="summary ? total(summary.resolved) : '-'"
      :caption="summary ? breakdown(summary.resolved) : undefined"
    />
    <StatCard label="Silenced" :value="summary?.silenced ?? '-'" />
  </div>

  <div class="flex flex-wrap items-center gap-3 mt-4">
    <el-select
      :model-value="filter.cluster"
      placeholder="All clusters"
      clearable
      filterable
      class="w-48"
      @update:model-value="(v?: string) => setQuery({ cluster: v || undefined })"
    >
      <el-option
        v-for="c in clusterStore.items"
        :key="c.clusterId"
        :label="c.clusterId"
        :value="c.clusterId"
      />
    </el-select>
    <el-select
      :model-value="filter.state"
      placeholder="All states"
      clearable
      class="w-36"
      @update:model-value="(v?: string) => setQuery({ state: v || undefined })"
    >
      <el-option label="Firing" value="firing" />
      <el-option label="Resolved" value="resolved" />
    </el-select>
    <el-select
      :model-value="severitiesOf(route.query)"
      placeholder="All severities"
      multiple
      collapse-tags
      clearable
      class="w-56"
      @update:model-value="(v: string[]) => setQuery({ severity: v.join(',') || undefined })"
    >
      <el-option v-for="s in SEVERITIES" :key="s" :label="s" :value="s" />
    </el-select>
    <el-select
      :model-value="filter.silenced"
      placeholder="Silenced or not"
      clearable
      class="w-40"
      @update:model-value="(v?: boolean) => setQuery({ silenced: v === undefined ? v : String(v) })"
    >
      <el-option label="Silenced" :value="true" />
      <el-option label="Not silenced" :value="false" />
    </el-select>
    <el-select
      :model-value="windowOf(route.query)"
      class="w-40"
      @update:model-value="
        (v: AlertWindow) => setQuery({ window: v === DEFAULT_WINDOW ? undefined : v })
      "
    >
      <el-option label="Last 24 hours" value="24h" />
      <el-option label="Last 7 days" value="7d" />
      <el-option label="Last 30 days" value="30d" />
    </el-select>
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
  </div>

  <el-alert
    v-if="unavailable.length"
    class="mt-4"
    type="warning"
    show-icon
    :closable="false"
    :title="`Alerts of ${unavailableText(unavailable)} are not shown.`"
  />

  <el-card class="mt-4 safe-card" shadow="never">
    <DataPlaneUnavailable v-if="failure" :failure="failure" @retry="loadList" />
    <template v-else>
      <el-table
        :data="rows"
        v-loading="loading"
        :element-loading-text="$loadingText"
        row-class-name="cursor-pointer"
        @row-click="
          (row: AlertItem) => router.push({ name: 'AlertDetail', params: { id: row.id } })
        "
      >
        <el-table-column label="Severity" width="110">
          <template #default="{ row }">
            <el-tag :type="SEVERITY_TAG[row.severity as AlertSeverity]" size="small">
              {{ row.severity }}
            </el-tag>
          </template>
        </el-table-column>
        <el-table-column label="Alert" min-width="280">
          <template #default="{ row }">
            <div class="font-medium">{{ row.name }}</div>
            <div class="text-[12px] text-[var(--el-text-color-secondary)] truncate">
              {{ row.summary }}
            </div>
          </template>
        </el-table-column>
        <el-table-column label="Subject" min-width="220">
          <template #default="{ row }">
            <AlertSubjectLink :subject="row.subject" />
            <div class="text-[12px] text-[var(--el-text-color-secondary)]">
              {{ row.subject.kind }} · {{ row.cluster }}
            </div>
          </template>
        </el-table-column>
        <el-table-column label="State" width="190">
          <template #default="{ row }">
            <div class="flex items-center gap-2">
              <el-tag :type="STATE_TAG[row.state as AlertState]" effect="plain" size="small">
                {{ row.state }}
              </el-tag>
              <el-tooltip v-if="row.silenced" :content="row.silences.join(', ')" placement="top">
                <el-tag type="info" effect="plain" size="small">silenced</el-tag>
              </el-tooltip>
            </div>
          </template>
        </el-table-column>
        <el-table-column label="Started" width="170">
          <template #default="{ row }">{{ formatTimeStr(row.startsAt) }}</template>
        </el-table-column>
        <el-table-column label="Last Seen" width="170">
          <template #default="{ row }">{{ formatTimeStr(row.lastSeenAt) }}</template>
        </el-table-column>
        <el-table-column label="Count" prop="count" width="80" align="right" />
      </el-table>
      <el-pagination
        v-model:current-page="page"
        v-model:page-size="pageSize"
        class="mt-4 justify-end"
        :page-sizes="[20, 50, 100]"
        :total="totalCount"
        layout="total, sizes, prev, pager, next"
        @current-change="loadList"
        @size-change="onSizeChange"
      />
    </template>
  </el-card>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Refresh } from '@element-plus/icons-vue'
import DataPlaneUnavailable from '@/components/Base/DataPlaneUnavailable.vue'
import StatCard from '@/components/Base/StatCard.vue'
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
import { dataPlaneFailureOf, type DataPlaneFailure } from '@/utils/httpStatus'
import AlertSubjectLink from './Components/AlertSubjectLink.vue'
import {
  DEFAULT_WINDOW,
  SCOPE_FILTERS,
  SEVERITIES,
  SEVERITY_TAG,
  STATE_TAG,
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

const filter = computed(() => filterFromQuery(route.query))
const scopes = computed(() =>
  (Object.keys(SCOPE_FILTERS) as ScopeKey[])
    .filter((key) => filter.value[key])
    .map((key) => ({ key, label: SCOPE_FILTERS[key], value: filter.value[key] })),
)

const setQuery = (patch: Record<string, string | undefined>) =>
  router.replace({ query: { ...route.query, ...patch } })

const rows = ref<AlertItem[]>([])
const totalCount = ref(0)
const unavailable = ref<UnavailableCluster[]>([])
const summary = ref<AlertSummary | null>(null)
const failure = ref<DataPlaneFailure>()
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)

const total = (c: SeverityCounts) => c.critical + c.warning + c.info
const breakdown = (c: SeverityCounts) => SEVERITIES.map((s) => `${s} ${c[s]}`).join(' · ')

// Responses of an older request must not overwrite a newer one.
const seq = { list: 0, summary: 0 }

async function loadList() {
  const id = ++seq.list
  loading.value = true
  failure.value = undefined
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
  } catch (e) {
    if (id === seq.list) failure.value = dataPlaneFailureOf(e)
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

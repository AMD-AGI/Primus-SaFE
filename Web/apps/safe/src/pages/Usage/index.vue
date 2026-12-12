<template>
  <div class="usage-page__header">
    <el-breadcrumb separator="/" class="usage-page__crumbs">
      <el-breadcrumb-item :to="cluster ? { path: '/usage', query: rangeQuery } : undefined">
        Usage
      </el-breadcrumb-item>
      <el-breadcrumb-item
        v-if="cluster"
        :to="workspace ? { path: '/usage', query: { ...rangeQuery, cluster } } : undefined"
      >
        {{ cluster }}
      </el-breadcrumb-item>
      <el-breadcrumb-item v-if="workspace">{{ workspace }}</el-breadcrumb-item>
    </el-breadcrumb>
    <UsageRangePicker v-model="range" @change="writeRange" />
  </div>

  <div class="usage-page__body">
    <DataPlaneUnavailable v-if="failure" :failure="failure" @retry="load" />

    <ClusterUsageCards
      v-else-if="!cluster"
      :items="clustersData?.items ?? []"
      :loading="clustersLoading"
      @select="goCluster"
    />

    <ClusterUsageDetail
      v-else-if="!workspace"
      v-model:sort="sort"
      :summary="workspacesData?.total ?? null"
      :current="clusterItem?.current ?? null"
      :series="clusterItem?.series ?? []"
      :items="workspacesData?.items ?? []"
      :loading="workspacesLoading || clustersLoading"
      @select="goWorkspace"
    />

    <WorkspaceUsagePanel v-else :data="workspaceData" :loading="workspaceLoading" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter, type LocationQuery } from 'vue-router'
import DataPlaneUnavailable from '@/components/Base/DataPlaneUnavailable.vue'
import { getUsageWorkspace, listUsageClusters, listUsageWorkspaces } from '@/services/usage'
import type {
  GetUsageWorkspaceResp,
  ListUsageClustersResp,
  ListUsageWorkspacesResp,
  UsageQuery,
} from '@/services/usage/type'
import { dataPlaneFailureOf, type DataPlaneFailure } from '@/utils/httpStatus'
import ClusterUsageCards from './Components/ClusterUsageCards.vue'
import ClusterUsageDetail from './Components/ClusterUsageDetail.vue'
import UsageRangePicker from './Components/UsageRangePicker.vue'
import WorkspaceUsagePanel from './Components/WorkspaceUsagePanel.vue'
import {
  buildUsageQuery,
  rangeFromQuery,
  rangeToQuery,
  type UsageRangeValue,
  type WorkspaceSort,
} from './usageUtils'

// Workload list length of the workspace detail.
const WORKLOAD_LIMIT = 5

const route = useRoute()
const router = useRouter()

const cluster = computed(() => (route.query.cluster as string) || '')
const workspace = computed(() => (route.query.workspace as string) || '')

// The range lives in the query next to the level, so a refresh or a shared link keeps it.
const range = ref<UsageRangeValue>(rangeFromQuery(route.query))
const rangeQuery = computed(() => rangeToQuery(rangeFromQuery(route.query)))
const sort = ref<WorkspaceSort>('occupancy')

const clustersData = ref<ListUsageClustersResp | null>(null)
const workspacesData = ref<ListUsageWorkspacesResp | null>(null)
const workspaceData = ref<GetUsageWorkspaceResp | null>(null)
const clustersLoading = ref(false)
const workspacesLoading = ref(false)
const workspaceLoading = ref(false)

// The cluster list and the workspace list must share one start / end / step, so the query is
// built when the range changes and reused while navigating between levels.
let query: UsageQuery = {}

// Responses of an older request must not overwrite a newer one.
const seq = { clusters: 0, workspaces: 0, workspace: 0 }

const failures = reactive<Record<keyof typeof seq, DataPlaneFailure | undefined>>({
  clusters: undefined,
  workspaces: undefined,
  workspace: undefined,
})

// The cluster level draws the cluster list's series too, so it fails when either request does.
const failure = computed(() => {
  if (workspace.value) return failures.workspace
  if (cluster.value) return failures.workspaces ?? failures.clusters
  return failures.clusters
})

const clusterItem = computed(
  () => clustersData.value?.items.find((i) => i.cluster === cluster.value) ?? null,
)

async function loadClusters() {
  const id = ++seq.clusters
  clustersLoading.value = true
  failures.clusters = undefined
  try {
    const res = await listUsageClusters(query)
    if (id === seq.clusters) clustersData.value = res
  } catch (e) {
    if (id === seq.clusters) failures.clusters = dataPlaneFailureOf(e)
  } finally {
    if (id === seq.clusters) clustersLoading.value = false
  }
}

async function loadWorkspaces() {
  const id = ++seq.workspaces
  workspacesLoading.value = true
  failures.workspaces = undefined
  try {
    const res = await listUsageWorkspaces(cluster.value, {
      ...query,
      sortBy: sort.value === 'name' ? undefined : sort.value,
      order: sort.value === 'name' ? undefined : 'desc',
    })
    if (id === seq.workspaces) workspacesData.value = res
  } catch (e) {
    if (id === seq.workspaces) failures.workspaces = dataPlaneFailureOf(e)
  } finally {
    if (id === seq.workspaces) workspacesLoading.value = false
  }
}

async function loadWorkspace() {
  const id = ++seq.workspace
  workspaceLoading.value = true
  failures.workspace = undefined
  try {
    const res = await getUsageWorkspace(workspace.value, { ...query, limit: WORKLOAD_LIMIT })
    if (id === seq.workspace) workspaceData.value = res
  } catch (e) {
    if (id === seq.workspace) failures.workspace = dataPlaneFailureOf(e)
  } finally {
    if (id === seq.workspace) workspaceLoading.value = false
  }
}

// Loads what the current level needs. The cluster list is the source of the cluster series,
// so it is also loaded on the cluster level, but only when it is not loaded yet.
function load() {
  if (workspace.value) return loadWorkspace()
  if (!clustersData.value) loadClusters()
  if (cluster.value) return loadWorkspaces()
}

function reload() {
  query = buildUsageQuery(range.value)
  clustersData.value = null
  workspacesData.value = null
  workspaceData.value = null
  load()
}

const goCluster = (name: string) =>
  router.push({ path: '/usage', query: { ...rangeQuery.value, cluster: name } })
const goWorkspace = (name: string) =>
  router.push({
    path: '/usage',
    query: { ...rangeQuery.value, cluster: cluster.value, workspace: name },
  })

// The picker only writes the query; the query watcher below reloads.
const writeRange = () =>
  router.replace({
    query: {
      cluster: cluster.value || undefined,
      workspace: workspace.value || undefined,
      ...rangeToQuery(range.value),
    },
  })

const rangeKey = (query: LocationQuery) => JSON.stringify(rangeToQuery(rangeFromQuery(query)))

// Back / forward can change the level and the range at once, so one watcher handles both.
watch(
  () => route.query,
  (now, before) => {
    if (route.name !== 'Usage') return
    if (rangeKey(now) === rangeKey(before)) return load()
    range.value = rangeFromQuery(now)
    reload()
  },
)
watch(sort, () => {
  if (cluster.value && !workspace.value) loadWorkspaces()
})
onMounted(reload)
</script>

<style scoped>
.usage-page__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px;
}
.usage-page__crumbs {
  font-size: var(--fs-title);
  line-height: 1.4;
}
.usage-page__crumbs :deep(.el-breadcrumb__item .el-breadcrumb__inner.is-link) {
  color: var(--safe-muted);
  font-weight: 500;
}
.usage-page__crumbs :deep(.el-breadcrumb__item .el-breadcrumb__inner.is-link:hover) {
  color: var(--safe-primary);
}
.usage-page__crumbs :deep(.el-breadcrumb__item:last-child .el-breadcrumb__inner) {
  color: var(--safe-text);
  font-weight: 500;
}
.usage-page__body {
  margin-top: 16px;
}
</style>

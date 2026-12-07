<template>
  <div v-loading="loading">
    <div class="flex items-center justify-between mb-4">
      <el-breadcrumb separator="/" class="suite-crumbs">
        <el-breadcrumb-item :to="{ path: '/addon-suites' }">Addon Suites</el-breadcrumb-item>
        <el-breadcrumb-item>{{ suiteName }}</el-breadcrumb-item>
      </el-breadcrumb>
      <el-button :icon="Refresh" @click="fetchDetail">Refresh</el-button>
    </div>

    <template v-if="detail">
      <el-card class="safe-card" shadow="never">
        <div class="flex flex-wrap items-start justify-between gap-x-10 gap-y-4">
          <div class="min-w-0">
            <div class="flex items-center gap-3">
              <h2 class="text-xl font-semibold">{{ detail.name }}</h2>
              <el-tag v-if="detail.paused" type="info">Paused</el-tag>
              <el-tag v-else :type="detail.ready ? 'success' : 'warning'">
                {{ detail.ready ? 'Ready' : 'Not ready' }}
              </el-tag>
            </div>
            <div class="suite-meta mt-2">
              <span>Namespace {{ detail.namespace }}</span>
              <span>{{ detail.services.length }} services</span>
              <span v-if="detail.clusterSelector?.names">
                Clusters {{ detail.clusterSelector.names.join(', ') || '-' }}
              </span>
              <span v-else>
                Clusters by labels {{ formatLabelSelector(detail.clusterSelector?.selector) }}
              </span>
              <span>Created {{ formatTimeStr(detail.creationTime) }}</span>
            </div>
          </div>
          <SuiteProgressBar
            :phases="clusterPhases"
            :total="matrix.rows.length"
            size="large"
            class="w-90 max-w-full"
          />
        </div>
        <el-alert
          v-if="!detail.ready && readyCondition?.message"
          :type="clusterPhases.Failed ? 'error' : 'warning'"
          :title="readyCondition.message"
          :closable="false"
          show-icon
          class="mt-4"
        />
      </el-card>

      <el-card class="mt-4 safe-card" shadow="never">
        <div class="flex flex-wrap items-center justify-between gap-3 mb-4">
          <div class="flex items-center">
            <div class="w-1 hx-16 bg-[var(--safe-primary)] mr-2 rounded-sm"></div>
            <span class="fs-subtitle font-medium">Clusters</span>
          </div>
          <el-segmented v-model="phaseFilter" :options="phaseOptions">
            <template #default="{ item }">
              <span class="inline-flex items-center gap-1">
                <i
                  v-if="item.tone"
                  class="state__dot"
                  :style="{ background: toneColor(item.tone) }"
                />
                {{ item.label }}
              </span>
            </template>
          </el-segmented>
        </div>
        <el-table
          ref="clusterTable"
          :data="visibleRows"
          row-key="name"
          empty-text="No cluster selected yet"
        >
          <el-table-column type="expand" width="40">
            <template #default="{ row }">
              <div class="svc-grid">
                <button
                  v-for="service in matrix.services"
                  :key="service"
                  type="button"
                  class="svc-grid__item"
                  :class="{ 'is-disabled': cellOf(row.name, service).label === 'Disabled' }"
                  @click="openCell(row, service)"
                >
                  <i
                    class="state__dot"
                    :style="{ background: toneColor(cellOf(row.name, service).tone) }"
                  />
                  <span class="truncate">{{ service }}</span>
                  <span
                    v-if="
                      !cellOf(row.name, service).quiet ||
                      cellOf(row.name, service).label === 'Disabled'
                    "
                    class="svc-grid__label"
                    :style="{ color: toneColor(cellOf(row.name, service).tone) }"
                  >
                    {{ cellOf(row.name, service).label }}
                  </span>
                </button>
              </div>
            </template>
          </el-table-column>
          <el-table-column label="Cluster" min-width="190">
            <template #default="{ row }">
              <div class="flex flex-col gap-1">
                <span class="font-semibold">{{ row.name }}</span>
                <span class="state" :style="{ color: toneColor(clusterPhaseTone(row.phase)) }">
                  <i class="state__dot" />{{ row.phase }}
                </span>
              </div>
            </template>
          </el-table-column>
          <el-table-column label="Services" min-width="150">
            <template #default="{ row }">
              <div v-if="summaryOf(row).reported" class="svc-count">
                <span>
                  <b>{{ summaryOf(row).ready }}</b> / {{ summaryOf(row).enabled }} ready
                </span>
                <div class="svc-count__bar">
                  <div
                    :style="{
                      width: `${(summaryOf(row).ready / Math.max(summaryOf(row).enabled, 1)) * 100}%`,
                    }"
                  />
                </div>
              </div>
              <span v-else class="text-[var(--el-text-color-placeholder)]">—</span>
            </template>
          </el-table-column>
          <el-table-column label="Needs attention" min-width="520">
            <template #default="{ row }">
              <div
                v-if="row.phase === 'Pending' || !summaryOf(row).reported"
                class="issue issue--quiet"
              >
                {{ row.message || 'Waiting for the controller' }}
              </div>
              <div v-else-if="!summaryOf(row).issues.length" class="issue issue--quiet">
                <el-icon :style="{ color: toneColor('ok') }"><CircleCheck /></el-icon>
                All services ready
              </div>
              <template v-else>
                <div
                  v-for="(line, i) in summaryOf(row).issues.slice(0, ISSUE_LINES)"
                  :key="i"
                  class="issue"
                >
                  <span class="issue__kind" :style="{ color: toneColor(line.tone) }">
                    <i class="state__dot" />{{ ISSUE_LABEL[line.kind] }}
                  </span>
                  <span class="issue__services">
                    <template v-for="(svc, j) in line.services" :key="svc">
                      <button type="button" class="issue__svc" @click="openCell(row, svc)">
                        {{ svc }}</button
                      ><span v-if="j < line.services.length - 1">, </span>
                    </template>
                  </span>
                  <el-tooltip
                    :content="line.text"
                    placement="top"
                    :show-after="300"
                    popper-class="max-w-120"
                  >
                    <span class="issue__text">
                      {{ line.text
                      }}<template v-if="line.since"> · since {{ clock(line.since) }}</template>
                    </span>
                  </el-tooltip>
                </div>
                <button
                  v-if="summaryOf(row).issues.length > ISSUE_LINES"
                  type="button"
                  class="issue__more"
                  @click="clusterTable?.toggleRowExpansion(row, true)"
                >
                  +{{ summaryOf(row).issues.length - ISSUE_LINES }} more
                </button>
              </template>
            </template>
          </el-table-column>
          <el-table-column label="" width="120" align="right">
            <template #default="{ row }">
              <el-button
                v-if="canRetryCluster(detail, row)"
                link
                type="primary"
                :icon="RefreshRight"
                :disabled="row.retryPending"
                :loading="retrying === row.name"
                @click="onRetry(row)"
              >
                {{ row.retryPending ? 'Pending' : 'Retry' }}
              </el-button>
            </template>
          </el-table-column>
        </el-table>
      </el-card>

      <el-card class="mt-4 safe-card" shadow="never">
        <div class="flex items-center mb-4">
          <div class="w-1 hx-16 bg-[var(--safe-primary)] mr-2 rounded-sm"></div>
          <span class="fs-subtitle font-medium">Services</span>
        </div>
        <el-table :data="detail.services">
          <el-table-column prop="name" label="Name" min-width="160" />
          <el-table-column label="Chart" min-width="300">
            <template #default="{ row }">
              <span class="break-all">{{ row.chart.url }}</span>
            </template>
          </el-table-column>
          <el-table-column label="Version" min-width="180">
            <template #default="{ row }">
              <div>{{ row.chart.version }}</div>
              <el-tooltip
                v-if="driftOf(row.name).length"
                :content="
                  driftOf(row.name)
                    .map((d) => `${d.cluster} ${d.version}`)
                    .join(', ')
                "
                placement="top"
              >
                <span class="text-[12px]" :style="{ color: toneColor('warn') }">
                  {{
                    driftOf(row.name).length === 1
                      ? '1 cluster on another version'
                      : `${driftOf(row.name).length} clusters on other versions`
                  }}
                </span>
              </el-tooltip>
            </template>
          </el-table-column>
          <el-table-column label="Depends On" min-width="200">
            <template #default="{ row }">{{ row.dependsOn?.join(', ') || '-' }}</template>
          </el-table-column>
          <el-table-column label="Enabled" min-width="100">
            <template #default="{ row }">{{ row.enabled ? 'Yes' : 'No' }}</template>
          </el-table-column>
        </el-table>
      </el-card>
    </template>

    <el-drawer v-model="drawer.visible" size="400px" :with-header="false" body-class="!p-0">
      <div v-if="drawer.cell && drawer.cluster" class="cell-drawer__body">
        <div class="cell-drawer__head">
          <div class="min-w-0">
            <div class="flex items-center gap-3">
              <h3 class="cell-drawer__title">{{ drawer.service }}</h3>
              <span
                class="state font-medium"
                :style="{ color: toneColor(serviceCellView(drawer.cell).tone) }"
              >
                <i class="state__dot" />{{ serviceCellView(drawer.cell).label }}
              </span>
            </div>
            <div class="cell-drawer__sub">on {{ drawer.cluster.name }} · suite {{ suiteName }}</div>
          </div>
          <el-button :icon="Close" text circle @click="drawer.visible = false" />
        </div>

        <div
          v-if="drawer.cell.message || failure"
          class="cell-drawer__reason"
          :style="{ borderColor: toneColor(serviceCellView(drawer.cell).tone) }"
        >
          <div class="cell-drawer__label">{{ failure?.label ?? 'Reason' }}</div>
          <div class="break-words whitespace-pre-wrap">{{ drawer.cell.message }}</div>
          <div
            v-if="failure?.recovery"
            class="mt-2 text-[12px] text-[var(--el-text-color-secondary)]"
          >
            {{ failure.recovery }}
          </div>
        </div>

        <dl class="cell-drawer__facts">
          <div class="col-span-2">
            <dt class="cell-drawer__label">Addon</dt>
            <dd class="flex items-center gap-2">
              <span class="font-mono">{{ drawer.cell.addon || '-' }}</span>
              <el-icon
                v-if="drawer.cell.addon"
                class="cursor-pointer text-[var(--el-text-color-secondary)] hover:text-[var(--el-color-primary)]"
                size="13"
                @click="copyText(drawer.cell.addon)"
              >
                <CopyDocument />
              </el-icon>
            </dd>
          </div>
          <div>
            <dt class="cell-drawer__label">Version</dt>
            <dd>
              {{ drawer.cell.version || '-' }}
              <span
                v-if="drawer.cell.version && drawerTarget && drawer.cell.version !== drawerTarget"
                :style="{ color: toneColor('warn') }"
              >
                (target {{ drawerTarget }})
              </span>
            </dd>
          </div>
          <div>
            <dt class="cell-drawer__label">Health</dt>
            <dd>
              {{
                drawer.cell.healthy === undefined
                  ? 'Not probed yet'
                  : drawer.cell.healthy
                    ? 'Healthy'
                    : 'Unhealthy'
              }}
            </dd>
          </div>
          <div>
            <dt class="cell-drawer__label">Started</dt>
            <dd>{{ formatTimeStr(drawer.cell.startedAt) }}</dd>
          </div>
          <div>
            <dt class="cell-drawer__label">
              {{ FINISHED_LABEL[drawer.cell.phase] ?? 'Finished' }}
            </dt>
            <dd>{{ formatTimeStr(drawer.cell.finishedAt) }}</dd>
          </div>
          <div>
            <dt class="cell-drawer__label">Duration</dt>
            <dd>{{ formatDuration(drawer.cell.startedAt, drawer.cell.finishedAt) }}</dd>
          </div>
        </dl>

        <div
          v-if="
            detail && drawer.cell.reason === 'Timeout' && canRetryCluster(detail, drawer.cluster)
          "
          class="cell-drawer__footer"
        >
          <span class="text-[12px] text-[var(--el-text-color-secondary)]">
            Restarts the wait of the timed-out services on {{ drawer.cluster.name }}.
          </span>
          <el-button
            type="primary"
            :icon="RefreshRight"
            :disabled="drawer.cluster.retryPending"
            :loading="retrying === drawer.cluster.name"
            @click="onRetry(drawer.cluster)"
          >
            {{ drawer.cluster.retryPending ? 'Retry pending' : 'Retry cluster' }}
          </el-button>
        </div>
      </div>
    </el-drawer>
  </div>
</template>
<script lang="ts" setup>
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { ElMessage, ElMessageBox, ElTable } from 'element-plus'
import { CircleCheck, Close, CopyDocument, Refresh, RefreshRight } from '@element-plus/icons-vue'
import {
  getAddonSuiteDetail,
  retryAddonSuiteCluster,
  type AddonSuiteDetail,
  type SuiteClusterStatus,
  type SuiteServicePhase,
  type SuiteServiceStatus,
} from '@/services'
import { copyText, formatTimeStr } from '@/utils'
import SuiteProgressBar from './Components/SuiteProgressBar.vue'
import {
  buildSuiteMatrix,
  canRetryCluster,
  clusterPhaseTone,
  countClusterPhases,
  failureView,
  formatDuration,
  formatLabelSelector,
  serviceCellView,
  summarizeCluster,
  URGENCY,
  type IssueKind,
  TONE_COLOR,
  type Tone,
  versionDrift,
} from './suiteStatus'

const route = useRoute()
const loading = ref(false)
const retrying = ref('')
const detail = ref<AddonSuiteDetail>()

const suiteName = computed(() => (route.query.name as string) || '')
const matrix = computed(() =>
  detail.value
    ? buildSuiteMatrix(detail.value)
    : { services: [], rows: [], cell: () => ({}) as SuiteServiceStatus },
)
const clusterPhases = computed(() => countClusterPhases(matrix.value.rows))
const readyCondition = computed(() => detail.value?.conditions?.find((c) => c.type === 'Ready'))

const toneColor = (tone: Tone) => TONE_COLOR[tone]

const ISSUE_LINES = 3
const ISSUE_LABEL: Record<IssueKind, string> = {
  failed: 'Failed',
  unhealthy: 'Unhealthy',
  working: 'In progress',
  blocked: 'Blocked',
  waiting: 'Waiting',
}
const clusterTable = ref<InstanceType<typeof ElTable>>()
const phaseFilter = ref('')
const summaries = computed(
  () => new Map(matrix.value.rows.map((r) => [r.name, summarizeCluster(r, matrix.value)])),
)
const summaryOf = (row: SuiteClusterStatus) => summaries.value.get(row.name)!
const drifts = computed(
  () =>
    new Map(
      (detail.value?.services ?? []).map((s) => [
        s.name,
        versionDrift(matrix.value, s.name, s.chart.version),
      ]),
    ),
)
const driftOf = (service: string) => drifts.value.get(service) ?? []
const phaseOptions = computed<{ label: string; value: string; tone?: Tone }[]>(() => [
  { label: `All ${matrix.value.rows.length}`, value: '' },
  ...URGENCY.filter((p) => clusterPhases.value[p]).map((phase) => ({
    label: `${phase} ${clusterPhases.value[phase]}`,
    value: phase,
    tone: clusterPhaseTone(phase),
  })),
])
const visibleRows = computed(() =>
  phaseFilter.value
    ? matrix.value.rows.filter((r) => r.phase === phaseFilter.value)
    : matrix.value.rows,
)
const clock = (raw: string) => formatTimeStr(raw).slice(11, 16)
const cellOf = (cluster: string, service: string) =>
  serviceCellView(matrix.value.cell(cluster, service))

const drawer = reactive<{
  visible: boolean
  cluster?: SuiteClusterStatus
  service: string
  cell?: SuiteServiceStatus
}>({ visible: false, service: '' })
const failure = computed(() => failureView(drawer.cell?.reason))
const drawerTarget = computed(
  () => detail.value?.services.find((s) => s.name === drawer.service)?.chart.version,
)
const FINISHED_LABEL: Partial<Record<SuiteServicePhase, string>> = {
  Ready: 'Ready at',
  Failed: 'Failed at',
}

const openCell = (cluster: SuiteClusterStatus, service: string) => {
  drawer.cluster = cluster
  drawer.service = service
  drawer.cell = matrix.value.cell(cluster.name, service)
  drawer.visible = true
}

const fetchDetail = async () => {
  if (!suiteName.value) return
  loading.value = true
  try {
    detail.value = await getAddonSuiteDetail(suiteName.value)
    if (drawer.visible && drawer.cluster) {
      const name = drawer.cluster.name
      drawer.cluster = matrix.value.rows.find((r) => r.name === name)
      drawer.cell = matrix.value.cell(name, drawer.service)
    }
  } finally {
    loading.value = false
  }
}

const onRetry = async (row: SuiteClusterStatus) => {
  await ElMessageBox.confirm(
    `Restart the wait for the services of suite ${suiteName.value} that timed out on cluster ${row.name}? The timeout counts from now, and helm is not run again. Fix the cause first.`,
    'Retry cluster',
    { confirmButtonText: 'Retry', cancelButtonText: 'Cancel', type: 'warning' },
  )
  retrying.value = row.name
  try {
    await retryAddonSuiteCluster(suiteName.value, row.name)
    ElMessage({ type: 'success', message: 'Retry requested' })
    await fetchDetail()
  } finally {
    retrying.value = ''
  }
}

watch(suiteName, fetchDetail)
onMounted(fetchDetail)
defineOptions({
  name: 'AddonSuiteDetailPage',
})
</script>
<style scoped>
.suite-crumbs :deep(.el-breadcrumb__item .el-breadcrumb__inner.is-link) {
  color: var(--el-text-color-secondary);
  font-weight: 500;
}
.suite-crumbs :deep(.el-breadcrumb__item .el-breadcrumb__inner.is-link:hover) {
  color: var(--el-color-primary);
}
.suite-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 0;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.suite-meta > span:not(:last-child)::after {
  content: '·';
  margin: 0 8px;
}
.state {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
}
.state__dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: currentColor;
  flex-shrink: 0;
}
.cell-drawer__body {
  display: flex;
  flex-direction: column;
  gap: 20px;
  min-height: 100%;
  padding: 20px 24px;
}
.cell-drawer__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
}
.cell-drawer__title {
  font-size: 18px;
  font-weight: 600;
  color: var(--el-text-color-primary);
}
.cell-drawer__sub {
  margin-top: 4px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.cell-drawer__label {
  margin-bottom: 4px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
.cell-drawer__reason {
  padding: 12px 14px;
  border-left: 3px solid;
  border-radius: 4px;
  background: var(--el-fill-color-light);
  font-size: 13px;
  line-height: 20px;
  color: var(--el-text-color-primary);
}
.cell-drawer__facts {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 18px 16px;
  padding-top: 20px;
  border-top: 1px solid var(--el-border-color-lighter);
  font-size: 14px;
  color: var(--el-text-color-primary);
}
.cell-drawer__footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: auto;
  padding-top: 16px;
  border-top: 1px solid var(--el-border-color-lighter);
}
.svc-count {
  display: flex;
  flex-direction: column;
  gap: 6px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.svc-count b {
  color: var(--el-text-color-primary);
  font-weight: 600;
}
.svc-count__bar {
  width: 96px;
  height: 4px;
  border-radius: 2px;
  background: var(--el-fill-color-darker);
  overflow: hidden;
}
.svc-count__bar > div {
  height: 100%;
  background: var(--el-color-success);
}
.issue {
  display: flex;
  align-items: baseline;
  gap: 10px;
  min-width: 0;
  font-size: 13px;
  line-height: 22px;
}
.issue--quiet {
  align-items: center;
  gap: 6px;
  color: var(--el-text-color-secondary);
}
.issue__kind {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex: 0 0 92px;
  font-weight: 500;
}
.issue__services {
  flex-shrink: 0;
  max-width: 45%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-primary);
  font-weight: 500;
}
.issue__svc {
  padding: 0;
  border: 0;
  background: none;
  color: inherit;
  font: inherit;
  cursor: pointer;
}
.issue__svc:hover {
  color: var(--el-color-primary);
  text-decoration: underline;
}
.issue__text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--el-text-color-secondary);
}
.issue__more {
  padding: 0;
  margin-left: 102px;
  border: 0;
  background: none;
  font-size: 12px;
  color: var(--el-color-primary);
  cursor: pointer;
}
.svc-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
  gap: 4px 16px;
  padding: 4px 16px 8px 56px;
}
.svc-grid__item {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  padding: 4px 8px;
  border: 0;
  border-radius: 4px;
  background: none;
  font-size: 13px;
  color: var(--el-text-color-primary);
  text-align: left;
  cursor: pointer;
}
.svc-grid__item:hover {
  background: var(--el-fill-color-light);
}
.svc-grid__item.is-disabled {
  color: var(--el-text-color-placeholder);
}
.svc-grid__label {
  margin-left: auto;
  flex-shrink: 0;
  font-size: 12px;
}
</style>

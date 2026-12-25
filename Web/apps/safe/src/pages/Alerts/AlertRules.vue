<template>
  <AlertTableLayout
    v-model:page="page"
    v-model:page-size="pageSize"
    :total="totalCount"
    :create-label="userStore.isManager ? 'New Rule' : undefined"
    @create="openNew"
    @refresh="load"
    @current-change="load"
    @size-change="reload"
  >
    <el-table
      :data="rows"
      height="100%"
      size="large"
      v-loading="loading"
      :element-loading-text="$loadingText"
      @filter-change="handleFilterChange"
    >
      <el-table-column label="Name" min-width="180">
        <template #default="{ row }">
          <el-link type="primary" @click="openRule(row)">{{ row.name }}</el-link>
          <div class="text-[12px] text-[var(--el-text-color-secondary)] truncate">
            {{ row.annotations?.summary }}
          </div>
        </template>
      </el-table-column>
      <el-table-column
        label="Type"
        prop="type"
        width="100"
        column-key="type"
        :filters="typeFilters"
        :filtered-value="query.type ? [query.type] : []"
        :filter-multiple="false"
      />
      <el-table-column
        label="Severity"
        width="112"
        column-key="severity"
        :filters="SEVERITY_FILTERS"
        :filtered-value="query.severity ? [query.severity] : []"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <el-tag :type="SEVERITY_TAG[row.severity as AlertSeverity]" size="small">
            {{ row.severity }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column
        label="Enabled"
        width="112"
        column-key="disabled"
        :filters="enabledFilters"
        :filtered-value="query.disabled === undefined ? [] : [String(query.disabled)]"
        :filter-multiple="false"
      >
        <template #default="{ row }">
          <el-switch
            :model-value="!row.disabled"
            :disabled="!userStore.isManager"
            :loading="toggling === row.name"
            @change="(v: string | number | boolean) => onToggle(row, Boolean(v))"
          />
        </template>
      </el-table-column>
      <el-table-column label="Condition" min-width="280" show-overflow-tooltip>
        <template #default="{ row }">
          <span class="font-mono text-[12px]">{{ describeCondition(row) }}</span>
        </template>
      </el-table-column>
      <el-table-column label="Clusters" min-width="160" show-overflow-tooltip>
        <template #default="{ row }">{{ describeClusters(row.clusters) }}</template>
      </el-table-column>
      <el-table-column label="Synced" width="100">
        <template #default="{ row }">
          <el-tooltip :disabled="row.syncedCount === row.clusterCount" placement="top">
            <template #content>
              <div v-for="s in unsynced(row)" :key="s.name">
                {{ s.name }}: {{ s.message || 'not synced yet' }}
              </div>
            </template>
            <el-tag
              :type="row.syncedCount === row.clusterCount ? 'success' : 'warning'"
              effect="plain"
              size="small"
            >
              {{ row.syncedCount }}/{{ row.clusterCount }}
            </el-tag>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column label="Channels" min-width="140" show-overflow-tooltip>
        <template #default="{ row }">{{ row.notification?.channels?.join(', ') || '-' }}</template>
      </el-table-column>
      <el-table-column label="Faults" min-width="170">
        <template #default="{ row }">
          <template v-if="row.faultStatus">
            {{ row.faultStatus.openFaults }} open, {{ row.faultStatus.isolatedNodes }} isolated
            <el-tooltip
              v-if="row.faultStatus.alertsWithoutNode"
              placement="top"
              :content="`${row.faultStatus.alertsWithoutNode} alerts have no node label, or their node is not in the cluster, so they make no fault`"
            >
              <el-tag type="warning" effect="plain" size="small" class="ml-1">
                {{ row.faultStatus.alertsWithoutNode }} without node
              </el-tag>
            </el-tooltip>
          </template>
          <template v-else>-</template>
        </template>
      </el-table-column>
      <el-table-column v-if="userStore.isManager" label="Actions" width="160" fixed="right">
        <template #default="{ row }">
          <div class="flex items-center">
            <el-tooltip content="Edit" placement="top">
              <el-button circle class="btn-primary-plain" :icon="Edit" @click="openRule(row)" />
            </el-tooltip>
            <el-tooltip content="New rule from this one" placement="top">
              <el-button
                circle
                class="btn-primary-plain"
                :icon="CopyDocument"
                @click="openClone(row)"
              />
            </el-tooltip>
            <el-tooltip content="Delete" placement="top">
              <el-button circle class="btn-danger-plain" :icon="Delete" @click="onDelete(row)" />
            </el-tooltip>
          </div>
        </template>
      </el-table-column>
    </el-table>
  </AlertTableLayout>

  <RuleDrawer v-model="drawer.visible" :rule="drawer.rule" :is-new="drawer.isNew" @saved="load" />
</template>

<script lang="ts" setup>
import { onMounted, reactive, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { CopyDocument, Delete, Edit } from '@element-plus/icons-vue'
import { deleteAlertRule, listAlertRules, replaceAlertRule } from '@/services/alert'
import type {
  AlertRule,
  AlertRuleQuery,
  AlertRuleSpec,
  AlertRuleType,
  AlertSeverity,
} from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import AlertTableLayout from './Components/AlertTableLayout.vue'
import RuleDrawer from './Components/RuleDrawer.vue'
import { SEVERITY_FILTERS, SEVERITY_TAG } from './alertView'
import { confirmDelete } from './confirmDelete'
import { describeClusters, describeCondition, specOf } from './ruleForm'

const userStore = useUserStore()

const typeFilters = [
  { text: 'Metric', value: 'metric' },
  { text: 'Log', value: 'log' },
]
const enabledFilters = [
  { text: 'Enabled', value: 'false' },
  { text: 'Disabled', value: 'true' },
]
const query = reactive<AlertRuleQuery>({})
const rows = ref<AlertRule[]>([])
const totalCount = ref(0)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)
const toggling = ref('')

const drawer = reactive<{ visible: boolean; rule?: AlertRuleSpec; isNew: boolean }>({
  visible: false,
  isNew: true,
})

const unsynced = (row: AlertRule) => (row.clusterStatus ?? []).filter((s) => !s.synced)

let seq = 0
async function load() {
  const id = ++seq
  loading.value = true
  try {
    const res = await listAlertRules({
      ...query,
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
  type?: AlertRuleType[]
  severity?: AlertSeverity[]
  disabled?: string[]
}) {
  if (filters.type) query.type = filters.type[0]
  if (filters.severity) query.severity = filters.severity[0]
  if (filters.disabled) {
    query.disabled = filters.disabled.length ? filters.disabled[0] === 'true' : undefined
  }
  reload()
}

const openDrawer = (rule: AlertRuleSpec | undefined, isNew: boolean) => {
  Object.assign(drawer, { visible: true, rule, isNew })
}
const openNew = () => openDrawer(undefined, true)
const openRule = (row: AlertRule) => openDrawer(specOf(row), false)
// The interface has no copy: a clone is a new rule filled from this one.
const openClone = (row: AlertRule) => openDrawer({ ...specOf(row), name: `${row.name}-copy` }, true)

const onToggle = async (row: AlertRule, enabled: boolean) => {
  toggling.value = row.name
  try {
    // The answer carries the generation the next replace has to send.
    Object.assign(row, await replaceAlertRule({ ...specOf(row), disabled: !enabled }))
    ElMessage.success(enabled ? 'Rule enabled' : 'Rule disabled')
  } finally {
    toggling.value = ''
  }
}

const onDelete = async (row: AlertRule) => {
  const consequence = 'It is removed from every cluster it runs on.'
  if (await confirmDelete('rule', row.name, () => deleteAlertRule(row.name), consequence)) load()
}

onMounted(load)

defineOptions({
  name: 'AlertRulesPage',
})
</script>

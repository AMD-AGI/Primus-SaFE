<template>
  <div class="flex flex-wrap items-center gap-3">
    <el-radio-group v-model="query.type" @change="reload">
      <el-radio-button value="">All</el-radio-button>
      <el-radio-button value="metric">Metric</el-radio-button>
      <el-radio-button value="log">Log</el-radio-button>
    </el-radio-group>
    <el-select
      v-model="query.severity"
      placeholder="All severities"
      clearable
      class="w-40"
      @change="reload"
    >
      <el-option v-for="s in SEVERITIES" :key="s" :label="s" :value="s" />
    </el-select>
    <el-select
      v-model="query.disabled"
      placeholder="Enabled or not"
      clearable
      class="w-40"
      @change="reload"
    >
      <el-option label="Enabled" :value="false" />
      <el-option label="Disabled" :value="true" />
    </el-select>
    <el-button class="ml-auto" :icon="Refresh" @click="load">Refresh</el-button>
    <el-button v-if="userStore.isManager" type="primary" :icon="Plus" @click="openNew">
      New Rule
    </el-button>
  </div>

  <el-card class="mt-4 safe-card" shadow="never">
    <el-table :data="rows" v-loading="loading" :element-loading-text="$loadingText">
      <el-table-column label="Name" min-width="180">
        <template #default="{ row }">
          <el-link type="primary" @click="openRule(row)">{{ row.name }}</el-link>
          <div class="text-[12px] text-[var(--el-text-color-secondary)] truncate">
            {{ row.annotations?.summary }}
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Type" prop="type" width="90" />
      <el-table-column label="Severity" width="110">
        <template #default="{ row }">
          <el-tag :type="SEVERITY_TAG[row.severity as AlertSeverity]" size="small">
            {{ row.severity }}
          </el-tag>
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
      <el-table-column label="Enabled" width="90">
        <template #default="{ row }">
          <el-switch
            :model-value="!row.disabled"
            :disabled="!userStore.isManager"
            :loading="toggling === row.name"
            @change="(v: string | number | boolean) => onToggle(row, Boolean(v))"
          />
        </template>
      </el-table-column>
      <el-table-column v-if="userStore.isManager" label="Actions" width="150" fixed="right">
        <template #default="{ row }">
          <div class="flex items-center gap-3">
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

  <RuleDrawer v-model="drawer.visible" :rule="drawer.rule" :is-new="drawer.isNew" @saved="load" />
</template>

<script lang="ts" setup>
import { onMounted, reactive, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CopyDocument, Delete, Edit, Plus, Refresh } from '@element-plus/icons-vue'
import { deleteAlertRule, listAlertRules, replaceAlertRule } from '@/services/alert'
import type { AlertRule, AlertRuleSpec, AlertRuleType, AlertSeverity } from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import RuleDrawer from './Components/RuleDrawer.vue'
import { SEVERITIES, SEVERITY_TAG } from './alertView'
import { describeClusters, describeCondition, specOf } from './ruleForm'

const userStore = useUserStore()

const query = reactive<{
  type: AlertRuleType | ''
  severity?: AlertSeverity | ''
  disabled?: boolean | ''
}>({ type: '' })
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
      type: query.type || undefined,
      severity: query.severity || undefined,
      disabled: typeof query.disabled === 'boolean' ? query.disabled : undefined,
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
    await replaceAlertRule({ ...specOf(row), disabled: !enabled })
    row.disabled = !enabled
    ElMessage.success(enabled ? 'Rule enabled' : 'Rule disabled')
  } finally {
    toggling.value = ''
  }
}

const onDelete = async (row: AlertRule) => {
  try {
    await ElMessageBox.confirm(
      `Delete rule ${row.name}? It is removed from every cluster it runs on.`,
      'Delete rule',
      { confirmButtonText: 'Delete', cancelButtonText: 'Cancel', type: 'warning' },
    )
  } catch {
    return
  }
  await deleteAlertRule(row.name)
  ElMessage.success('Rule deleted')
  load()
}

onMounted(load)

defineOptions({
  name: 'AlertRulesPage',
})
</script>

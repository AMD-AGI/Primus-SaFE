<template>
  <div class="flex flex-wrap items-center gap-3">
    <el-radio-group v-model="state" @change="reload">
      <el-radio-button value="">All</el-radio-button>
      <el-radio-button value="active">Active</el-radio-button>
      <el-radio-button value="pending">Pending</el-radio-button>
      <el-radio-button value="expired">Expired</el-radio-button>
    </el-radio-group>
    <el-button class="ml-auto" :icon="Refresh" @click="load">Refresh</el-button>
    <el-button v-if="userStore.isManager" type="primary" :icon="Plus" @click="openCreate()">
      New Silence
    </el-button>
  </div>

  <el-alert
    v-if="unavailable.length"
    class="mt-4"
    type="warning"
    show-icon
    :closable="false"
    :title="`Silences acting on the alerts of ${unavailableText(unavailable)} may be missing.`"
  />
  <el-alert
    v-if="truncated.length"
    class="mt-4"
    type="warning"
    show-icon
    :closable="false"
    :title="`Silences acting on older alerts of ${truncated.join(', ')} may be missing: their alerts were read only in part.`"
  />

  <el-card class="mt-4 safe-card" shadow="never">
    <el-table :data="rows" v-loading="loading" :element-loading-text="$loadingText">
      <el-table-column label="Name" min-width="200">
        <template #default="{ row }">
          <div class="font-medium">{{ row.name }}</div>
          <div class="text-[12px] text-[var(--el-text-color-secondary)] truncate">
            {{ row.comment }}
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Matchers" min-width="300">
        <template #default="{ row }">
          <div class="flex flex-wrap gap-1">
            <el-tag
              v-for="m in row.matchers"
              :key="formatMatcher(m)"
              type="info"
              effect="plain"
              size="small"
            >
              {{ formatMatcher(m) }}
            </el-tag>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="State" width="110">
        <template #default="{ row }">
          <el-tag :type="SILENCE_STATE_TAG[row.state as SilenceState]" size="small">
            {{ row.state }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Starts" width="170">
        <template #default="{ row }">{{ formatTimeStr(row.startsAt) }}</template>
      </el-table-column>
      <el-table-column label="Ends" width="170">
        <template #default="{ row }">{{ formatTimeStr(row.endsAt) }}</template>
      </el-table-column>
      <el-table-column label="Created By" prop="createdBy" width="140" />
      <el-table-column label="Actions" :width="userStore.isManager ? 200 : 90" fixed="right">
        <template #default="{ row }">
          <div class="flex items-center gap-3">
            <el-tooltip content="Alerts it holds back" placement="top">
              <el-button
                circle
                class="btn-primary-plain"
                :icon="View"
                @click="router.push({ path: '/alerts', query: { silence: row.name } })"
              />
            </el-tooltip>
            <template v-if="userStore.isManager">
              <el-tooltip content="New silence from this one" placement="top">
                <el-button
                  circle
                  class="btn-primary-plain"
                  :icon="CopyDocument"
                  @click="openCreate(row)"
                />
              </el-tooltip>
              <el-tooltip v-if="row.state !== 'expired'" content="End now" placement="top">
                <el-button
                  circle
                  class="btn-warning-plain"
                  :icon="CircleClose"
                  @click="onExpire(row)"
                />
              </el-tooltip>
              <el-tooltip content="Delete" placement="top">
                <el-button circle class="btn-danger-plain" :icon="Delete" @click="onDelete(row)" />
              </el-tooltip>
            </template>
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

  <SilenceDialog v-model="dialogVisible" :from="copyFrom" @created="reload" />
</template>

<script lang="ts" setup>
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { CircleClose, CopyDocument, Delete, Plus, Refresh, View } from '@element-plus/icons-vue'
import { deleteSilence, expireSilence, listSilences } from '@/services/alert'
import type { Silence, SilenceState, UnavailableCluster } from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { formatTimeStr } from '@/utils'
import SilenceDialog from './Components/SilenceDialog.vue'
import { SILENCE_STATE_TAG, formatMatcher, unavailableText } from './alertView'
import { confirmDelete } from './confirmDelete'

const router = useRouter()
const userStore = useUserStore()

const state = ref<SilenceState | ''>('')
const rows = ref<Silence[]>([])
const totalCount = ref(0)
const unavailable = ref<UnavailableCluster[]>([])
const truncated = ref<string[]>([])
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)

const dialogVisible = ref(false)
const copyFrom = ref<Silence>()

let seq = 0
async function load() {
  const id = ++seq
  loading.value = true
  try {
    const res = await listSilences({
      state: state.value || undefined,
      limit: pageSize.value,
      offset: (page.value - 1) * pageSize.value,
    })
    if (id !== seq) return
    rows.value = res.items ?? []
    totalCount.value = res.totalCount
    unavailable.value = res.unavailableClusters ?? []
    truncated.value = res.truncatedClusters ?? []
  } finally {
    if (id === seq) loading.value = false
  }
}

function reload() {
  page.value = 1
  load()
}

const openCreate = (from?: Silence) => {
  copyFrom.value = from
  dialogVisible.value = true
}

const onExpire = async (row: Silence) => {
  try {
    await ElMessageBox.confirm(
      `End silence ${row.name} now? The alerts it holds back will notify again.`,
      'End silence',
      { confirmButtonText: 'End now', cancelButtonText: 'Cancel', type: 'warning' },
    )
  } catch {
    return
  }
  await expireSilence(row.name)
  ElMessage.success('Silence ended')
  load()
}

const onDelete = async (row: Silence) => {
  if (await confirmDelete('silence', row.name, () => deleteSilence(row.name))) load()
}

onMounted(load)

defineOptions({
  name: 'AlertSilencesPage',
})
</script>

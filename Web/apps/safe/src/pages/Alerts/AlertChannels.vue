<template>
  <div class="flex items-center gap-3">
    <el-button class="ml-auto" :icon="Refresh" @click="load">Refresh</el-button>
    <el-button v-if="userStore.isManager" type="primary" :icon="Plus" @click="openDialog()">
      New Channel
    </el-button>
  </div>

  <el-card class="mt-4 safe-card" shadow="never">
    <el-table :data="rows" v-loading="loading" :element-loading-text="$loadingText">
      <el-table-column label="Name" prop="name" min-width="160" />
      <el-table-column label="Type" prop="type" width="100" />
      <el-table-column label="Sends To" min-width="200" show-overflow-tooltip>
        <template #default="{ row }">
          <template v-if="row.type === 'email'">{{ row.recipients?.join(', ') || '-' }}</template>
          <el-tag v-else :type="row.urlSet ? 'success' : 'warning'" effect="plain" size="small">
            {{ row.urlSet ? 'URL set' : row.urlUnreadable ? 'URL unreadable' : 'URL not set' }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Default Template" min-width="140">
        <template #default="{ row }">{{ row.defaultTemplate || '-' }}</template>
      </el-table-column>
      <el-table-column label="Used By" min-width="160" show-overflow-tooltip>
        <template #default="{ row }">{{ row.references?.join(', ') || '-' }}</template>
      </el-table-column>
      <el-table-column label="Default Channel" width="130">
        <template #default="{ row }">{{ row.default ? 'Yes' : '-' }}</template>
      </el-table-column>
      <el-table-column label="Enabled" width="90">
        <template #default="{ row }">
          <el-switch
            :model-value="!row.disabled"
            :disabled="!userStore.isManager"
            :loading="busy === row.name"
            @change="(v: string | number | boolean) => onToggle(row, Boolean(v))"
          />
        </template>
      </el-table-column>
      <el-table-column label="Created" width="170">
        <template #default="{ row }">{{ formatTimeStr(row.creationTime) }}</template>
      </el-table-column>
      <el-table-column v-if="userStore.isManager" label="Actions" width="150" fixed="right">
        <template #default="{ row }">
          <div class="flex items-center gap-3">
            <el-tooltip content="Send a test message" placement="top">
              <el-button
                circle
                class="btn-primary-plain"
                :icon="Promotion"
                :loading="testing === row.name"
                @click="onTest(row)"
              />
            </el-tooltip>
            <el-tooltip content="Edit" placement="top">
              <el-button circle class="btn-primary-plain" :icon="Edit" @click="openDialog(row)" />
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

  <ChannelDialog v-model="dialogVisible" :channel="editing" @saved="load" />
</template>

<script lang="ts" setup>
import { onMounted, ref } from 'vue'
import { ElMessage } from 'element-plus'
import { Delete, Edit, Plus, Promotion, Refresh } from '@element-plus/icons-vue'
import { deleteChannel, listChannels, replaceChannel, testChannel } from '@/services/alert'
import type { NotificationChannel } from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { formatTimeStr } from '@/utils'
import ChannelDialog from './Components/ChannelDialog.vue'
import { confirmDelete } from './confirmDelete'
import { channelSpecOf } from './notification'

const userStore = useUserStore()

const rows = ref<NotificationChannel[]>([])
const totalCount = ref(0)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)
const busy = ref('')
const testing = ref('')

const dialogVisible = ref(false)
const editing = ref<NotificationChannel>()

let seq = 0
async function load() {
  const id = ++seq
  loading.value = true
  try {
    const res = await listChannels({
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

const openDialog = (row?: NotificationChannel) => {
  editing.value = row
  dialogVisible.value = true
}

const onToggle = async (row: NotificationChannel, enabled: boolean) => {
  busy.value = row.name
  try {
    // The answer carries the resourceVersion the next replace has to send.
    Object.assign(row, await replaceChannel({ ...channelSpecOf(row), disabled: !enabled }))
    ElMessage.success(enabled ? 'Channel enabled' : 'Channel disabled')
  } finally {
    busy.value = ''
  }
}

const onTest = async (row: NotificationChannel) => {
  testing.value = row.name
  try {
    const res = await testChannel(row.name)
    const code = res.statusCode ? ` (HTTP ${res.statusCode})` : ''
    if (res.delivered) ElMessage.success(`Test message delivered${code}`)
    else ElMessage.error(`Test message not delivered${code}: ${res.error || 'no reason given'}`)
  } finally {
    testing.value = ''
  }
}

const onDelete = async (row: NotificationChannel) => {
  if (await confirmDelete('channel', row.name, () => deleteChannel(row.name))) load()
}

onMounted(load)

defineOptions({
  name: 'AlertChannelsPage',
})
</script>

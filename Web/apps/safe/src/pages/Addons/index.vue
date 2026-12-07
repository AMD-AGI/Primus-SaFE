<template>
  <div>
    <el-text class="block textx-18 font-500" tag="b">Addons</el-text>
    <el-button
      type="primary"
      round
      :icon="Plus"
      class="m-t-4 text-black"
      @click="
        () => {
          state.showDialog = true
          state.curAction = 'Create'
          state.curName = ''
        }
      "
    >
      Create Addon
    </el-button>
  </div>
  <el-card class="mt-6 safe-card" shadow="never">
    <el-table
      :height="'calc(100vh / var(--zoom) - 215px)'"
      :data="state.rowData"
      size="large"
      class="m-t-4"
      v-loading="loading"
      :element-loading-text="$loadingText"
    >
      <el-table-column prop="releaseName" label="Name/Release Name" min-width="240">
        <template #default="{ row }">
          <div class="flex flex-col items-start">
            <el-link type="primary" class="pointer-events-none">{{ row.name }}</el-link>
            <div class="text-[13px] text-gray-400">
              {{ row.releaseName }}
              <el-icon
                class="cursor-pointer hover:text-blue-500 transition"
                size="11"
                @click="copyText(row.releaseName)"
              >
                <CopyDocument />
              </el-icon>
            </div>
          </div>
        </template>
      </el-table-column>
      <el-table-column prop="namespace" label="Namespace" min-width="160">
        <template #default="{ row }">
          {{ row.namespace || '-' }}
        </template>
      </el-table-column>
      <el-table-column prop="status" label="Status" min-width="120">
        <template #default="{ row }">
          <el-tooltip
            :disabled="!row.status?.description"
            :content="row.status?.description"
            placement="top"
            popper-class="max-w-120 whitespace-pre-wrap"
          >
            <el-tag :type="row.status?.status === 'deployed' ? 'success' : 'danger'">
              {{ row.status?.status || row?.phase || '-' }}
            </el-tag>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column label="Health" min-width="160">
        <template #default="{ row }">
          <el-tooltip
            :disabled="!row.health?.message"
            :content="row.health?.message"
            placement="top"
          >
            <el-tag v-if="row.health" :type="addonHealthView(row.health).tag">
              {{ addonHealthView(row.health).label }}
            </el-tag>
            <span v-else>-</span>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column label="Suite" min-width="160">
        <template #default="{ row }">
          <div v-if="row.suite" class="flex flex-col items-start">
            <el-link type="primary" @click="goSuite(row.suite)">{{ row.suite }}</el-link>
            <div class="text-[13px] text-gray-400">{{ row.service }}</div>
          </div>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column prop="template" label="Template" min-width="220">
        <template #default="{ row }">
          {{ row.template || '-' }}
        </template>
      </el-table-column>
      <el-table-column prop="creationTime" label="Creation Time" min-width="170">
        <template #default="{ row }">
          {{ formatTimeStr(row.creationTime) }}
        </template>
      </el-table-column>

      <el-table-column label="Actions" width="120" fixed="right">
        <template #default="{ row }">
          <el-tooltip :content="row.suite ? suiteManagedTip(row) : 'Delete'" placement="top">
            <el-button
              circle
              size="default"
              class="btn-danger-plain"
              :icon="Delete"
              :disabled="!!row.suite"
              @click="onDelete(row)"
            />
          </el-tooltip>
          <el-tooltip :content="row.suite ? suiteManagedTip(row) : 'Edit'" placement="top">
            <el-button
              circle
              class="btn-primary-plain"
              :icon="Edit"
              size="default"
              :disabled="!!row.suite"
              @click="openDialog(row)"
            />
          </el-tooltip>
        </template>
      </el-table-column>
    </el-table>
  </el-card>

  <DeployDialog
    v-model:visible="state.showDialog"
    :action="state.curAction"
    :name="state.curName"
    @success="getAddonList"
  />
</template>
<script lang="ts" setup>
import { ref, onMounted, reactive, h, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Edit, Delete, Plus, CopyDocument } from '@element-plus/icons-vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { getAddonsList, type AddonsData, deleteAddon } from '@/services'
import { useClusterStore } from '@/stores/cluster'
import DeployDialog from '../AddonTemp/Components/DeployDialog.vue'
import { addonHealthView } from '../AddonSuites/suiteStatus'
import { copyText, formatTimeStr } from '@/utils'

const state = reactive({
  showDialog: false,
  curAction: '',
  curName: '',
  rowData: [] as AddonsData[],
})

const router = useRouter()
const clusterStore = useClusterStore()
const loading = ref(false)

const getAddonList = async () => {
  const cluster = clusterStore.currentClusterId
  if (!cluster) {
    state.rowData = []
    return
  }
  loading.value = true
  try {
    const res = await getAddonsList(cluster)
    state.rowData = res.items || []
  } finally {
    loading.value = false
  }
}

const suiteManagedTip = (row: AddonsData) =>
  `Managed by suite ${row.suite}; change it through the suite`

const goSuite = (name: string) => router.push({ path: '/addon-suites/detail', query: { name } })

const openDialog = (row: AddonsData) => {
  state.curAction = 'Edit'
  state.showDialog = true
  state.curName = row.name
  getAddonList()
}

const onDelete = (row: AddonsData) => {
  const msg = h('span', null, [
    'Are you sure you want to delete addon: ',
    h('span', { style: 'color: var(--el-color-primary); font-weight: 600' }, row.name),
    ' ?',
  ])

  ElMessageBox.confirm(msg, 'Delete addon', {
    confirmButtonText: 'Delete',
    cancelButtonText: 'Cancel',
    type: 'warning',
  }).then(async () => {
    await deleteAddon(row.cluster, row.name)
    ElMessage({
      type: 'success',
      message: 'Delete completed',
    })
    getAddonList()
  })
}

watch(() => clusterStore.currentClusterId, getAddonList)

onMounted(() => {
  getAddonList()
})
defineOptions({
  name: 'AddonsPage',
})
</script>

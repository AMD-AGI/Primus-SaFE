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
            <el-link type="primary" @click="openDrawer(row)">{{ row.name }}</el-link>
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
            <el-tag :type="statusView(row).type">{{ statusView(row).label }}</el-tag>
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
          <div class="flex items-center gap-3">
            <el-tooltip :content="row.suite ? suiteManagedTip(row) : 'Delete'" placement="top">
              <span>
                <el-button
                  circle
                  size="default"
                  class="btn-danger-plain"
                  :icon="Delete"
                  :disabled="!!row.suite"
                  @click="onDelete(row)"
                />
              </span>
            </el-tooltip>
            <el-tooltip :content="row.suite ? suiteManagedTip(row) : 'Edit'" placement="top">
              <span>
                <el-button
                  circle
                  class="btn-primary-plain"
                  :icon="Edit"
                  size="default"
                  :disabled="!!row.suite"
                  @click="openDialog(row)"
                />
              </span>
            </el-tooltip>
          </div>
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

  <el-drawer v-model="drawer.visible" size="480px" :with-header="false" body-class="!p-0">
    <div v-if="drawer.addon" class="detail-drawer__body">
      <div class="detail-drawer__head">
        <div class="min-w-0">
          <h3 class="detail-drawer__title break-all">{{ drawer.addon.name }}</h3>
          <div class="detail-drawer__sub">on {{ drawer.addon.cluster }}</div>
          <div class="flex flex-wrap items-center gap-2 mt-3">
            <el-tag :type="statusView(drawer.addon).type">
              {{ statusView(drawer.addon).label }}
            </el-tag>
            <el-tag v-if="drawer.addon.health" :type="addonHealthView(drawer.addon.health).tag">
              {{ addonHealthView(drawer.addon.health).label }}
            </el-tag>
          </div>
        </div>
        <el-button :icon="Close" text circle @click="drawer.visible = false" />
      </div>

      <div
        v-if="drawer.addon.status?.description"
        class="detail-drawer__reason"
        :style="{ borderColor: `var(--el-color-${statusView(drawer.addon).type})` }"
      >
        <div class="detail-drawer__label">Helm</div>
        <div class="break-words whitespace-pre-wrap">{{ drawer.addon.status.description }}</div>
      </div>

      <dl class="detail-drawer__facts">
        <div class="col-span-2">
          <dt class="detail-drawer__label">Release name</dt>
          <dd class="flex items-center gap-2">
            <span class="font-mono break-all">{{ drawer.addon.releaseName }}</span>
            <el-icon
              class="cursor-pointer text-[var(--el-text-color-secondary)] hover:text-[var(--el-color-primary)]"
              size="13"
              @click="copyText(drawer.addon.releaseName)"
            >
              <CopyDocument />
            </el-icon>
          </dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Namespace</dt>
          <dd>{{ drawer.addon.namespace || '-' }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Template</dt>
          <dd class="break-all">{{ drawer.addon.template || '-' }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Chart version</dt>
          <dd>{{ drawer.addon.status?.chartVersion || '-' }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Revision</dt>
          <dd>{{ drawer.addon.status?.version || '-' }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">First deployed</dt>
          <dd>{{ formatTimeStr(drawer.addon.status?.firstDeployed) }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Last deployed</dt>
          <dd>{{ formatTimeStr(drawer.addon.status?.lastDeployed) }}</dd>
        </div>
        <template v-if="drawer.addon.suite">
          <div>
            <dt class="detail-drawer__label">Suite</dt>
            <dd>{{ drawer.addon.suite }}</dd>
          </div>
          <div>
            <dt class="detail-drawer__label">Service</dt>
            <dd>{{ drawer.addon.service || '-' }}</dd>
          </div>
        </template>
        <div>
          <dt class="detail-drawer__label">Health since</dt>
          <dd>{{ formatTimeStr(drawer.addon.health?.lastTransitionTime) }}</dd>
        </div>
        <div>
          <dt class="detail-drawer__label">Created</dt>
          <dd>{{ formatTimeStr(drawer.addon.creationTime) }}</dd>
        </div>
        <div v-if="drawer.addon.health?.message" class="col-span-2">
          <dt class="detail-drawer__label">Health message</dt>
          <dd class="break-words whitespace-pre-wrap">{{ drawer.addon.health.message }}</dd>
        </div>
        <div v-if="drawer.addon.description" class="col-span-2">
          <dt class="detail-drawer__label">Description</dt>
          <dd class="break-words whitespace-pre-wrap">{{ drawer.addon.description }}</dd>
        </div>
      </dl>

      <div>
        <div class="detail-drawer__label flex items-center gap-2">
          Values
          <el-icon
            v-if="drawer.addon.values"
            class="cursor-pointer hover:text-[var(--el-color-primary)]"
            size="12"
            @click="copyText(drawer.addon.values)"
          >
            <CopyDocument />
          </el-icon>
        </div>
        <pre v-if="drawer.addon.values" class="detail-drawer__code">{{ drawer.addon.values }}</pre>
        <div v-else class="text-[13px] text-[var(--el-text-color-secondary)]">
          Not set; the template's default values apply.
        </div>
      </div>
      <div v-if="drawer.addon.status?.notes">
        <div class="detail-drawer__label">Notes</div>
        <pre class="detail-drawer__code">{{ drawer.addon.status.notes }}</pre>
      </div>
    </div>
  </el-drawer>
</template>
<script lang="ts" setup>
import { ref, onMounted, reactive, h, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Edit, Delete, Plus, CopyDocument, Close } from '@element-plus/icons-vue'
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

const drawer = reactive({ visible: false, addon: undefined as AddonsData | undefined })

const openDrawer = (row: AddonsData) => {
  drawer.addon = row
  drawer.visible = true
}

const statusView = (row: AddonsData): { type: 'success' | 'danger'; label: string } => ({
  type: row.status?.status === 'deployed' ? 'success' : 'danger',
  label: row.status?.status || row.phase || '-',
})

const suiteManagedTip = (row: AddonsData) =>
  `Managed by suite ${row.suite}; change it through the suite`

const goSuite = (name: string) => router.push({ path: '/addon-suites/detail', query: { name } })

const openDialog = (row: AddonsData) => {
  state.curAction = 'Edit'
  state.showDialog = true
  state.curName = row.name
  getAddonList()
}

const onDelete = async (row: AddonsData) => {
  const msg = h('span', null, [
    'Are you sure you want to delete addon: ',
    h('span', { style: 'color: var(--el-color-primary); font-weight: 600' }, row.name),
    ' ?',
  ])

  try {
    await ElMessageBox.confirm(msg, 'Delete addon', {
      confirmButtonText: 'Delete',
      cancelButtonText: 'Cancel',
      type: 'warning',
    })
  } catch {
    return
  }
  await deleteAddon(row.cluster, row.name)
  ElMessage({
    type: 'success',
    message: 'Delete completed',
  })
  getAddonList()
}

watch(() => clusterStore.currentClusterId, getAddonList)

onMounted(() => {
  getAddonList()
})
defineOptions({
  name: 'AddonsPage',
})
</script>

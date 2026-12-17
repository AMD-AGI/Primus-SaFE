<template>
  <div>
    <el-text class="block textx-18 font-500" tag="b">Storage</el-text>
    <el-button
      type="primary"
      round
      :icon="Plus"
      class="m-t-4 text-black"
      @click="showCreate = true"
    >
      Create Storage
    </el-button>
  </div>
  <el-card class="mt-6 safe-card" shadow="never">
    <el-table
      :height="'calc(100vh / var(--zoom) - 200px)'"
      :data="tableData"
      size="large"
      class="m-t-2"
      v-loading="loading"
      :element-loading-text="$loadingText"
    >
      <el-table-column prop="storageClusterId" label="ID" min-width="160" :fixed="true">
        <template #default="{ row }">
          <el-link type="primary" @click="toDetail(row.storageClusterId)">
            {{ row.storageClusterId }}
          </el-link>
        </template>
      </el-table-column>
      <el-table-column prop="clusterId" label="Cluster" min-width="120" />
      <el-table-column prop="type" label="Type" min-width="80" />
      <el-table-column prop="phase" label="Phase" min-width="110">
        <template #default="{ row }">
          <el-tooltip :content="row.message" :disabled="!row.message" placement="top">
            <el-tag :type="phaseTagType(row.phase)">{{ row.phase || 'Pending' }}</el-tag>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column prop="health" label="Health" min-width="140">
        <template #default="{ row }">
          <el-tag v-if="row.health" :type="healthTagType(row.health)">{{ row.health }}</el-tag>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column label="Raw capacity" min-width="220">
        <template #default="{ row }">
          <template v-if="row.capacity?.bytesTotal">
            <el-progress :percentage="usedPercent(row)" :stroke-width="8" />
            <span class="text-12px text-[var(--el-text-color-secondary)]">
              {{ formatBinaryBytes(row.capacity.bytesUsed) }} /
              {{ formatBinaryBytes(row.capacity.bytesTotal) }}
            </span>
          </template>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column label="Nodes" min-width="80">
        <template #default="{ row }">{{ row.nodes?.length ?? 0 }}</template>
      </el-table-column>
      <el-table-column label="Data disks" min-width="100">
        <template #default="{ row }">{{ countDisks(row).devices }}</template>
      </el-table-column>
      <el-table-column prop="creationTime" label="Created" min-width="170">
        <template #default="{ row }">{{ formatTimeStr(row.creationTime) }}</template>
      </el-table-column>

      <el-table-column label="Actions" width="120" fixed="right">
        <template #default="{ row }">
          <el-tooltip content="Delete" placement="top">
            <el-button
              circle
              size="default"
              class="btn-danger-plain"
              :icon="Delete"
              :disabled="row.phase === 'Deleting'"
              @click="openDelete(row)"
            />
          </el-tooltip>
          <el-tooltip content="Change data disks" placement="top">
            <el-button
              circle
              class="btn-primary-plain"
              :icon="Edit"
              size="default"
              :disabled="row.phase === 'Deleting'"
              @click="openScale(row)"
            />
          </el-tooltip>
        </template>
      </el-table-column>
    </el-table>
  </el-card>

  <CreateDialog v-model:visible="showCreate" @success="fetchData()" />
  <ScaleDialog v-model:visible="showScale" :storage="curStorage" @success="fetchData()" />
  <DeleteDialog v-model:visible="showDelete" :storage="curStorage" @success="fetchData()" />
</template>
<script lang="ts" setup>
import { ref, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { Delete, Edit, Plus } from '@element-plus/icons-vue'
import { getStorageClusters, type StorageClusterItem } from '@/services'
import { formatTimeStr } from '@/utils'
import CreateDialog from './Components/CreateDialog.vue'
import ScaleDialog from './Components/ScaleDialog.vue'
import DeleteDialog from './Components/DeleteDialog.vue'
import {
  phaseTagType,
  healthTagType,
  formatBinaryBytes,
  usedPercent,
  countDisks,
} from './storageNodes'

const router = useRouter()
const loading = ref(false)
const tableData = ref([] as StorageClusterItem[])
const showCreate = ref(false)
const showScale = ref(false)
const showDelete = ref(false)
const curStorage = ref<StorageClusterItem>()

const fetchData = async () => {
  try {
    loading.value = true
    const res = await getStorageClusters()
    tableData.value = res?.items || []
  } catch (err) {
    if (err instanceof Error) throw err
  } finally {
    loading.value = false
  }
}

const toDetail = (id: string) => {
  router.push({ name: 'storageDetail', params: { id } })
}

const openScale = (row: StorageClusterItem) => {
  curStorage.value = row
  showScale.value = true
}

const openDelete = (row: StorageClusterItem) => {
  curStorage.value = row
  showDelete.value = true
}

onMounted(() => {
  fetchData()
})

defineOptions({
  name: 'storagePage',
})
</script>
<style scoped></style>

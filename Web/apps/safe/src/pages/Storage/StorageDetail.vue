<template>
  <!-- Header -->
  <div class="w-header">
    <div class="w-row">
      <div class="w-left">
        <el-button @click="router.back()" :icon="ArrowLeft" text type="primary" class="mr-2 mt-1">
          Back
        </el-button>
        <h1 class="w-name">{{ id }}</h1>
        <el-tag v-if="detail" class="ml-2" :type="phaseTagType(detail.phase)">
          {{ detail.phase || 'Pending' }}
        </el-tag>
      </div>
      <div v-if="detail">
        <el-button :icon="Refresh" @click="fetchData()">Refresh</el-button>
        <el-button :icon="Delete" :disabled="deleting" @click="showDelete = true">Delete</el-button>
        <el-button
          type="primary"
          :icon="Edit"
          class="text-black"
          :disabled="deleting"
          @click="showScale = true"
        >
          Change data disks
        </el-button>
      </div>
    </div>
  </div>

  <div v-loading="loading && !detail" :element-loading-text="$loadingText">
    <el-alert
      v-if="detail?.message"
      :title="detail.message"
      :type="detail.phase === 'Failed' ? 'error' : 'warning'"
      :closable="false"
      show-icon
      class="mt-4"
    />

    <el-card class="mt-4 safe-card" shadow="never">
      <el-descriptions v-if="detail" :column="2" border>
        <el-descriptions-item label="Cluster">{{ detail.clusterId }}</el-descriptions-item>
        <el-descriptions-item label="Type">{{ detail.type }}</el-descriptions-item>
        <el-descriptions-item label="Ceph cluster">
          <code>{{ detail.ceph?.namespace || '-' }}/{{ detail.ceph?.name || '-' }}</code>
        </el-descriptions-item>
        <el-descriptions-item label="Health">
          <el-tag v-if="detail.health" :type="healthTagType(detail.health)">
            {{ detail.health }}
          </el-tag>
          <span v-else>-</span>
        </el-descriptions-item>
        <el-descriptions-item label="Raw capacity" :span="2">
          <template v-if="detail.capacity?.bytesTotal">
            <el-progress :percentage="usedPercent(detail)" :stroke-width="10" class="max-w-420px" />
            <span class="text-[var(--el-text-color-secondary)]">
              {{ formatBinaryBytes(detail.capacity.bytesUsed) }} used of
              {{ formatBinaryBytes(detail.capacity.bytesTotal) }},
              {{ formatBinaryBytes(detail.capacity.bytesAvailable) }} available
            </span>
          </template>
          <span v-else>-</span>
        </el-descriptions-item>
        <el-descriptions-item label="Data disks">
          {{ disks.devices }} on {{ detail.nodeStatus.length }} nodes
        </el-descriptions-item>
        <el-descriptions-item label="Storage daemons">
          {{ disks.readyOsds }} running
        </el-descriptions-item>
        <el-descriptions-item label="Deletion policy">
          {{ detail.deletionPolicy || '-' }}
        </el-descriptions-item>
        <el-descriptions-item label="Erase removed data disks">
          {{ detail.wipeRemovedDisks ? 'Yes' : 'No' }}
        </el-descriptions-item>
        <template v-if="detail.ceph?.provision">
          <el-descriptions-item label="Replica size">
            {{ detail.ceph.provision.replicaSize ?? '-' }}
          </el-descriptions-item>
          <el-descriptions-item label="Object store">
            {{ detail.ceph.provision.objectStore === false ? 'No' : 'Yes' }}
          </el-descriptions-item>
        </template>
        <el-descriptions-item label="Created">
          {{ formatTimeStr(detail.creationTime) }}
        </el-descriptions-item>
      </el-descriptions>
    </el-card>

    <el-card v-if="detail?.removals.length" class="mt-4 safe-card" shadow="never">
      <el-text class="block font-500" tag="b">Data disks being removed</el-text>
      <el-table :data="detail.removals" size="large" class="m-t-2">
        <el-table-column prop="node" label="Node" min-width="170" />
        <el-table-column label="Device" min-width="260">
          <template #default="{ row }">
            <code>{{ row.device }}</code>
          </template>
        </el-table-column>
        <el-table-column label="Storage daemon" min-width="130">
          <template #default="{ row }">{{ row.osdId ? `osd.${row.osdId}` : '-' }}</template>
        </el-table-column>
        <el-table-column label="Step" min-width="300">
          <template #default="{ row }">
            <el-tag :type="row.phase === 'Pending' ? 'info' : 'warning'" size="small" class="mr-2">
              {{ row.phase }}
            </el-tag>
            {{ removalStepText(row) }}
            <div v-if="row.message" class="text-[var(--el-color-danger)]">{{ row.message }}</div>
          </template>
        </el-table-column>
        <el-table-column label="Erase" width="150">
          <template #default="{ row }">
            {{ row.wipe ? 'Yes' : 'No' }}
            <el-button
              v-if="row.phase === 'Wiping'"
              link
              type="primary"
              class="ml-2"
              @click="onSkipErase"
            >
              Skip
            </el-button>
          </template>
        </el-table-column>
      </el-table>
      <div v-if="!detail.wipeRemovedDisks" class="mt-2 text-[var(--el-color-warning-dark-2)]">
        The removed data disks are not erased and are not picked as blank data disks later.
      </div>
    </el-card>

    <el-card v-if="detail" class="mt-4 safe-card" shadow="never">
      <el-text class="block font-500" tag="b">Nodes</el-text>
      <el-table :data="nodeRows" size="large" class="m-t-2">
        <el-table-column prop="name" label="Node" min-width="170" />
        <el-table-column prop="flavor" label="Flavor" min-width="110">
          <template #default="{ row }">{{ row.flavor || '-' }}</template>
        </el-table-column>
        <el-table-column label="Data disks" min-width="120">
          <template #default="{ row }">
            {{ row.devices.length }}
            <span
              v-if="row.requested !== row.devices.length"
              class="text-[var(--el-text-color-secondary)]"
            >
              / {{ row.requested }} requested
            </span>
          </template>
        </el-table-column>
        <el-table-column label="Devices" min-width="320">
          <template #default="{ row }">
            <div v-for="d in row.devices" :key="d">
              <code>{{ d }}</code>
            </div>
            <span v-if="!row.devices.length">-</span>
          </template>
        </el-table-column>
        <el-table-column label="Storage daemons" min-width="240">
          <template #default="{ row }">
            <el-tag
              v-for="osd in row.osds"
              :key="osd.id"
              :type="osd.ready ? 'success' : 'warning'"
              size="small"
              class="mr-1 mb-1"
            >
              osd.{{ osd.id }}
            </el-tag>
            <span v-if="!row.osds.length">-</span>
          </template>
        </el-table-column>
      </el-table>
    </el-card>
  </div>

  <ScaleDialog v-model:visible="showScale" :storage="detail" @success="fetchData()" />
  <DeleteDialog v-model:visible="showDelete" :storage="detail" @success="onDeleted" />
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { ArrowLeft, Delete, Edit, Refresh } from '@element-plus/icons-vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  getStorageCluster,
  editStorageCluster,
  type StorageClusterItem,
  type StorageDeletionPolicy,
} from '@/services'
import { formatTimeStr } from '@/utils'
import ScaleDialog from './Components/ScaleDialog.vue'
import DeleteDialog from './Components/DeleteDialog.vue'
import {
  phaseTagType,
  healthTagType,
  formatBinaryBytes,
  usedPercent,
  countDisks,
  removalStepText,
} from './storageNodes'

const props = defineProps<{ id: string }>()

const REFRESH_INTERVAL = 15_000

const router = useRouter()
const loading = ref(false)
const detail = ref<StorageClusterItem>()
const showScale = ref(false)
const showDelete = ref(false)
let timer: ReturnType<typeof setInterval> | undefined

const deleting = computed(() => detail.value?.phase === 'Deleting')
const disks = computed(() => countDisks(detail.value ?? { nodeStatus: [] }))

// Observed nodes joined with the disk count requested for them, plus requested nodes not observed yet
const nodeRows = computed(() => {
  const storage = detail.value
  if (!storage) return []
  const requested = new Map(storage.nodes.map((n) => [n.name, n.diskCount]))
  const observed = storage.nodeStatus.map((n) => ({
    name: n.name,
    flavor: n.flavor ?? '',
    devices: n.devices ?? [],
    osds: n.osds ?? [],
    requested: requested.get(n.name) ?? n.devices?.length ?? 0,
  }))
  const names = new Set(observed.map((n) => n.name))
  const waiting = storage.nodes
    .filter((n) => !names.has(n.name))
    .map((n) => ({ name: n.name, flavor: '', devices: [], osds: [], requested: n.diskCount }))
  return [...observed, ...waiting]
})

const fetchData = async () => {
  try {
    loading.value = true
    detail.value = await getStorageCluster(props.id)
  } catch (err) {
    // A storage that was being deleted is gone once the deletion has finished
    if (!deleting.value) throw err
    router.replace({ name: 'Storage' })
  } finally {
    loading.value = false
  }
}

// A storage whose backend is kept is gone at once; a destroyed one stays until the teardown ends
const onDeleted = (policy: StorageDeletionPolicy) => {
  if (policy === 'Destroy') fetchData()
  else router.replace({ name: 'Storage' })
}

// Completes the removal of a data disk without erasing it
const onSkipErase = async () => {
  if (!detail.value) return
  await ElMessageBox.confirm(
    'Finish the removal without erasing the data disks? A data disk that is not erased is not picked as a blank data disk later.',
    'Skip erasing',
    { confirmButtonText: 'Skip erasing', cancelButtonText: 'Cancel', type: 'warning' },
  )
  await editStorageCluster(detail.value.storageClusterId, { wipeRemovedDisks: false })
  ElMessage({ type: 'success', message: 'Request submitted' })
  fetchData()
}

onMounted(() => {
  fetchData()
  timer = setInterval(fetchData, REFRESH_INTERVAL)
})

onBeforeUnmount(() => {
  if (timer) clearInterval(timer)
})

defineOptions({
  name: 'storageDetailPage',
})
</script>

<template>
  <div>
    <div class="batch-row">
      <span class="batch-label">Set all nodes of flavor</span>
      <el-select
        v-model="batch.flavorId"
        placeholder="Flavor"
        style="width: 180px"
        :disabled="locked"
      >
        <el-option v-for="f in flavors" :key="f.flavorId" :label="f.flavorId" :value="f.flavorId" />
      </el-select>
      <span class="batch-label">to</span>
      <el-input-number
        v-model="batch.diskCount"
        :min="0"
        :max="batchMax"
        :disabled="locked || !batch.flavorId"
        controls-position="right"
        style="width: 110px"
      />
      <span class="batch-label">data disks</span>
      <el-button :disabled="locked || !batch.flavorId" @click="onApplyBatch">Apply</el-button>
    </div>

    <el-table :data="rows" size="default" class="mt-3" :max-height="maxHeight">
      <el-table-column label="Node" min-width="190">
        <template #default="{ row }">
          {{ row.nodeId }}
          <el-tooltip v-if="row.taints.length" :content="row.taints.join(', ')" placement="top">
            <el-tag size="small" type="warning" class="ml-1">Tainted</el-tag>
          </el-tooltip>
        </template>
      </el-table-column>
      <el-table-column prop="flavorId" label="Flavor" min-width="110">
        <template #default="{ row }">{{ row.flavorId || '-' }}</template>
      </el-table-column>
      <el-table-column label="Flavor data disks" min-width="170">
        <template #default="{ row }">
          <span v-if="row.dataDiskCount > 0">
            {{ formatBinaryBytes(row.dataDiskBytes) }} × {{ row.dataDiskCount }}
            <el-tag v-if="row.dataDiskType" size="small" type="info" class="ml-1">
              {{ row.dataDiskType }}
            </el-tag>
          </span>
          <span v-else class="text-[var(--el-text-color-secondary)]">none</span>
        </template>
      </el-table-column>
      <el-table-column v-if="showGiven" label="In storage" width="100">
        <template #default="{ row }">{{ row.givenDiskCount }}</template>
      </el-table-column>
      <el-table-column label="Data disks" width="150">
        <template #default="{ row }">
          <el-tooltip
            :content="limitReason(row)"
            :disabled="!limitReason(row)"
            placement="top"
          >
            <el-input-number
              v-model="row.diskCount"
              :min="0"
              :max="rowMaxDiskCount(row, tolerateTaints)"
              :disabled="locked || !isRowSelectable(row)"
              controls-position="right"
              style="width: 110px"
            />
          </el-tooltip>
        </template>
      </el-table-column>
    </el-table>
  </div>
</template>

<script lang="ts" setup>
import { computed, reactive, watch } from 'vue'
import {
  isRowSelectable,
  rowMaxDiskCount,
  applyFlavorDiskCount,
  flavorDiskCount,
  formatBinaryBytes,
  type StorageNodeRow,
} from '../storageNodes'

const props = withDefaults(
  defineProps<{
    // Whether the column with the data disks already in the storage is shown
    showGiven?: boolean
    // Whether the disk counts are read-only
    locked?: boolean
    // Whether tainted nodes can be given more data disks
    tolerateTaints?: boolean
    maxHeight?: string
  }>(),
  { showGiven: false, locked: false, tolerateTaints: true, maxHeight: undefined },
)
const rows = defineModel<StorageNodeRow[]>('rows', { required: true })

const batch = reactive({ flavorId: '', diskCount: 0 })

// Flavors with data disks among the selectable rows
const flavors = computed(() => {
  const seen = new Map<string, number>()
  for (const row of rows.value) {
    if (!row.flavorId || !isRowSelectable(row)) continue
    seen.set(row.flavorId, Math.max(seen.get(row.flavorId) ?? 0, row.dataDiskCount))
  }
  return [...seen].map(([flavorId, dataDiskCount]) => ({ flavorId, dataDiskCount }))
})
const batchMax = computed(
  () => flavors.value.find((f) => f.flavorId === batch.flavorId)?.dataDiskCount ?? 0,
)

// Why the disk count of a row cannot be changed or raised; empty when it can
const limitReason = (row: StorageNodeRow) => {
  if (row.otherStorageClusterId) {
    return `The data disks of this node are used by storage ${row.otherStorageClusterId}`
  }
  if (!isRowSelectable(row)) return 'The node flavor of this node has no data disks'
  if (row.taints.length && !props.tolerateTaints) {
    return 'The storage daemons do not tolerate the taints of this node. Turn on "Tolerate node taints" to add its data disks'
  }
  return ''
}

// The batch count starts at the disk count the nodes of the chosen flavor have
watch(
  () => batch.flavorId,
  (flavorId) => {
    batch.diskCount = flavorDiskCount(rows.value, flavorId)
  },
)

const onApplyBatch = () => {
  applyFlavorDiskCount(rows.value, batch.flavorId, batch.diskCount, props.tolerateTaints)
}
</script>
<style scoped>
.batch-row {
  display: flex;
  align-items: center;
  gap: 10px;
}
.batch-label {
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
</style>

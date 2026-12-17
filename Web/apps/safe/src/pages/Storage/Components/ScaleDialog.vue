<template>
  <el-drawer
    :model-value="visible"
    :title="`Data disks of ${storage?.storageClusterId ?? ''}`"
    :close-on-click-modal="false"
    size="860px"
    :before-close="onCancel"
    destroy-on-close
    direction="rtl"
    append-to-body
    @open="onOpen"
  >
    <div v-loading="loading" class="scale-body">
      <el-alert v-if="locked" type="warning" :closable="false" show-icon class="mb-4">
        A data disk is being removed from the storage. The nodes can be changed again once the
        removal has finished.
      </el-alert>
      <el-alert v-else type="info" :closable="false" show-icon class="mb-4">
        Each node gives data disks of its node flavor to the storage. Raising the number of a node
        adds blank data disks; lowering it removes the data disks added last, and 0 takes the node
        out of the storage.
      </el-alert>

      <div class="taint-row">
        <el-switch v-model="tolerate" :disabled="locked || tolerateLocked" />
        <span class="taint-label">Tolerate node taints</span>
        <span class="taint-note">{{ taintNote }}</span>
      </div>

      <NodeDiskTable
        v-model:rows="rows"
        show-given
        :locked="locked"
        :tolerate-taints="tolerate"
        max-height="max(360px, calc(100vh - 500px))"
      />

      <div v-if="wipeRelevant" class="wipe-box">
        <el-alert type="warning" :closable="false" show-icon>
          The data of a removed data disk is moved to the remaining data disks first, one disk at a
          time. This can take hours. A removal is refused while the remaining data disks cannot hold
          the data or a pool would lose its copies.
        </el-alert>
        <el-checkbox v-model="wipe" class="mt-2">Erase the data disks after removal</el-checkbox>
        <div v-if="wipe" class="wipe-note">
          An erased data disk is blank again and can be added to a storage later.
        </div>
        <el-alert v-else type="error" :closable="false" show-icon class="mt-1">
          A data disk that is not erased keeps its old storage data. It is
          <b>not picked as a blank data disk</b> when data disks are added later, and the storage
          operator may start its removed storage daemon again while other data disks of the node
          stay in the storage.
        </el-alert>
      </div>
    </div>

    <template #footer>
      <div class="scale-footer">
        <span class="scale-summary">
          <template v-if="addition.disks > 0">
            + {{ addition.disks }} data disks on {{ addition.nodes }} nodes,
            {{ formatBinaryBytes(addition.bytes) }} raw
          </template>
          <template v-if="addition.disks > 0 && removal.disks > 0">; </template>
          <span v-if="removal.disks > 0" class="scale-summary--removal">
            − {{ removal.disks }} data disks on {{ removal.nodes }} nodes,
            {{ formatBinaryBytes(removal.bytes) }} raw
          </span>
          <template v-if="!addition.disks && !removal.disks">
            No data disks added or removed
          </template>
        </span>
        <el-button @click="onCancel">Cancel</el-button>
        <el-button type="primary" :loading="submitting" :disabled="!changed" @click="onSubmit">
          Confirm
        </el-button>
      </div>
    </template>
  </el-drawer>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import {
  getStorageCluster,
  getStorageNodes,
  editStorageCluster,
  type StorageClusterItem,
  type PatchStorageClusterPayload,
} from '@/services'
import NodeDiskTable from './NodeDiskTable.vue'
import {
  buildNodeRows,
  toStorageNodes,
  hasNodeChanges,
  hasActiveRemoval,
  clampTaintedRows,
  countTaintedAdditions,
  summarizeAddition,
  summarizeRemoval,
  formatBinaryBytes,
  type StorageNodeRow,
} from '../storageNodes'

const props = defineProps<{
  visible: boolean
  storage?: StorageClusterItem
}>()
const emit = defineEmits(['update:visible', 'success'])

const loading = ref(false)
const submitting = ref(false)
const rows = ref<StorageNodeRow[]>([])
// The storage cluster as read when the drawer opened
const current = ref<StorageClusterItem>()
// Whether removed data disks are erased; erasing is the default of a new removal
const wipe = ref(true)
// Whether data disks are added on nodes carrying taints the storage daemons do not tolerate
const tolerate = ref(false)

const addition = computed(() => summarizeAddition(rows.value))
const removal = computed(() => summarizeRemoval(rows.value))
const locked = computed(() => hasActiveRemoval(current.value))
const nodesChanged = computed(
  () => !locked.value && hasNodeChanges(rows.value, current.value?.nodes),
)
// Erasing applies when data disks are being removed or are about to be
const wipeRelevant = computed(
  () => (!locked.value && removal.value.disks > 0) || !!current.value?.removals.length,
)
const wipeChanged = computed(
  () => wipeRelevant.value && !!current.value && wipe.value !== current.value.wipeRemovedDisks,
)
// A Ceph cluster installed by the storage cluster tolerates node taints from the start
const tolerateLocked = computed(
  () => !!current.value && (current.value.tolerateNodeTaints || !!current.value.ceph?.provision),
)
const tolerateChanged = computed(() => !!current.value && tolerate.value && !tolerateLocked.value)
const taintedCount = computed(() => rows.value.filter((row) => row.taints.length).length)
const taintNote = computed(() => {
  if (tolerateLocked.value) return 'Data disks are added on tainted nodes too.'
  if (tolerate.value) {
    return 'Adding data disks on a tainted node lets the storage daemons tolerate every taint and restarts the running ones in turn. This cannot be turned off again.'
  }
  return taintedCount.value
    ? `${taintedCount.value} tainted nodes are skipped: no data disks are added on them.`
    : 'Tainted nodes are skipped: no data disks are added on them.'
})
const changed = computed(() => nodesChanged.value || wipeChanged.value || tolerateChanged.value)

watch(tolerate, (on) => {
  if (!on) clampTaintedRows(rows.value)
})

const onOpen = async () => {
  rows.value = []
  current.value = undefined
  wipe.value = true
  tolerate.value = false
  if (!props.storage) return
  try {
    loading.value = true
    const [storage, nodes] = await Promise.all([
      getStorageCluster(props.storage.storageClusterId),
      getStorageNodes(props.storage.clusterId),
    ])
    current.value = storage
    // Removals already requested keep the choice made for them
    wipe.value = storage.removals.length ? storage.wipeRemovedDisks : true
    rows.value = buildNodeRows(nodes?.items || [], storage)
    tolerate.value = storage.tolerateNodeTaints || !!storage.ceph?.provision
  } finally {
    loading.value = false
  }
}

const onCancel = () => {
  emit('update:visible', false)
}

// The sentences of the confirmation, one per kind of change
const confirmText = () => {
  const id = current.value?.storageClusterId
  const parts: string[] = []
  if (nodesChanged.value && addition.value.disks > 0) {
    parts.push(
      `Add ${addition.value.disks} data disks (${formatBinaryBytes(addition.value.bytes)} raw) on ${addition.value.nodes} nodes to storage ${id}. The storage starts moving data onto the new disks.`,
    )
    const tainted = countTaintedAdditions(rows.value)
    if (tainted > 0) {
      parts.push(
        `${tainted} of the nodes are tainted: the storage daemons are set to tolerate every taint and the running storage daemons are restarted in turn.`,
      )
    }
  }
  if (nodesChanged.value && removal.value.disks > 0) {
    parts.push(
      `Remove ${removal.value.disks} data disks (${formatBinaryBytes(removal.value.bytes)} raw) on ${removal.value.nodes} nodes from storage ${id}. Their data is moved to the remaining data disks first.`,
      wipe.value
        ? 'The removed data disks are erased afterwards.'
        : 'The removed data disks are not erased and are not picked as blank data disks later.',
    )
  }
  if (tolerateChanged.value) {
    parts.push('Tolerating node taints cannot be turned off again.')
  }
  return parts.join(' ')
}

const onSubmit = async () => {
  if (!current.value || submitting.value) return
  const text = confirmText()
  if (text) {
    await ElMessageBox.confirm(text, 'Change data disks', {
      confirmButtonText: 'Confirm',
      cancelButtonText: 'Cancel',
      type: 'warning',
    })
  }
  const payload: PatchStorageClusterPayload = {}
  if (nodesChanged.value) payload.nodes = toStorageNodes(rows.value, current.value.nodes)
  if (wipeChanged.value) payload.wipeRemovedDisks = wipe.value
  if (tolerateChanged.value) payload.tolerateNodeTaints = true
  try {
    submitting.value = true
    await editStorageCluster(current.value.storageClusterId, payload)
    ElMessage({ type: 'success', message: 'Request submitted' })
    emit('update:visible', false)
    emit('success')
  } finally {
    submitting.value = false
  }
}
</script>
<style scoped>
.scale-body {
  min-height: 200px;
}
.taint-row {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 12px;
}
.taint-label {
  font-size: 14px;
  font-weight: 600;
}
.taint-note {
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.wipe-box {
  margin-top: 16px;
}
.wipe-note {
  margin-left: 24px;
  font-size: 13px;
  line-height: 1.5;
  color: var(--el-text-color-secondary);
}
.scale-footer {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 12px;
}
.scale-summary {
  margin-right: auto;
  font-size: 13px;
  font-weight: 600;
}
.scale-summary--removal {
  color: var(--el-color-danger);
}
</style>

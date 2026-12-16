<template>
  <el-dialog
    :model-value="visible"
    title="Create Storage"
    :width="form.mode === 'create' ? '900px' : '560px'"
    :close-on-click-modal="false"
    :before-close="onCancel"
    destroy-on-close
    append-to-body
    @open="onOpen"
  >
    <el-form ref="formRef" :model="form" :rules="rules" label-width="140px">
      <el-form-item label="Mode" prop="mode">
        <el-radio-group v-model="form.mode">
          <el-radio value="adopt">Take over an existing Ceph</el-radio>
          <el-radio value="create">Create a new Ceph</el-radio>
        </el-radio-group>
      </el-form-item>
      <el-form-item label="Cluster" prop="clusterId">
        <el-select
          v-model="form.clusterId"
          placeholder="Select the cluster that hosts the storage"
          class="w-full"
          :loading="loadingClusters"
          @change="onClusterChange"
        >
          <el-option
            v-for="c in clusters"
            :key="c.clusterId"
            :label="c.clusterId"
            :value="c.clusterId"
          />
        </el-select>
      </el-form-item>
      <el-form-item label="Name" prop="name">
        <el-input v-model="form.name" maxlength="63" @input="nameEdited = true" />
      </el-form-item>
      <el-form-item label="Type" prop="type">
        <el-select v-model="form.type" class="w-full">
          <el-option label="Ceph" value="ceph" />
        </el-select>
      </el-form-item>
      <el-form-item label="Ceph namespace" prop="cephNamespace">
        <el-input v-model="form.cephNamespace" placeholder="rook-ceph" />
      </el-form-item>
      <el-form-item label="Ceph cluster name" prop="cephName">
        <el-input v-model="form.cephName" placeholder="rook-ceph" />
      </el-form-item>

      <template v-if="form.mode === 'create'">
        <el-form-item label="Nodes" prop="nodes">
          <div v-loading="loadingNodes" class="w-full">
            <NodeDiskTable v-if="rows.length" v-model:rows="rows" max-height="280px" />
            <span v-else class="text-[var(--el-text-color-secondary)]">
              {{ form.clusterId ? 'The cluster has no nodes' : 'Select a cluster first' }}
            </span>
          </div>
        </el-form-item>
        <el-form-item label="Replica size" prop="replicaSize">
          <el-input-number
            v-model="form.replicaSize"
            :min="1"
            :max="maxReplicaSize"
            controls-position="right"
            style="width: 110px"
            @change="replicaEdited = true"
          />
          <span class="form-hint">
            Copies of the data, each on a different node. {{ selection.nodes }} nodes give
            {{ selection.disks }} data disks, {{ formatBinaryBytes(selection.bytes) }} raw.
          </span>
        </el-form-item>
        <el-form-item label="Object store" prop="objectStore">
          <el-switch v-model="form.objectStore" />
          <span class="form-hint">An S3 compatible object store on the same data disks.</span>
        </el-form-item>
      </template>
    </el-form>
    <el-alert v-if="form.mode === 'adopt'" type="info" :closable="false" show-icon>
      The Ceph cluster at this location is taken over together with its nodes and data disks. Data
      disks are added and removed from the storage afterwards.
    </el-alert>
    <el-alert v-else type="info" :closable="false" show-icon>
      The Rook operator and a Ceph cluster are installed on the selected nodes, with a block pool, a
      shared filesystem, the object store and their storage classes. The data disks must be blank;
      the daemons of the storage run on the selected nodes only.
    </el-alert>

    <template #footer>
      <el-button @click="onCancel">Cancel</el-button>
      <el-button type="primary" :loading="submitting" @click="onSubmit">Confirm</el-button>
    </template>
  </el-dialog>
</template>

<script lang="ts" setup>
import { computed, reactive, ref, watch } from 'vue'
import { type FormInstance, type FormRules, ElMessage } from 'element-plus'
import {
  getClusters,
  getStorageNodes,
  addStorageCluster,
  type ClusterItem,
  type CephStorageSpec,
} from '@/services'
import NodeDiskTable from './NodeDiskTable.vue'
import {
  buildNodeRows,
  toStorageNodes,
  summarizeAddition,
  formatBinaryBytes,
  type StorageNodeRow,
} from '../storageNodes'

const MAX_REPLICA_SIZE = 3

defineProps<{
  visible: boolean
}>()
const emit = defineEmits(['update:visible', 'success'])

const createInitialForm = () => ({
  mode: 'adopt' as 'adopt' | 'create',
  clusterId: '',
  name: '',
  type: 'ceph',
  cephNamespace: '',
  cephName: '',
  replicaSize: 1,
  objectStore: true,
})
const form = reactive(createInitialForm())
const formRef = ref<FormInstance>()

const clusters = ref<ClusterItem[]>([])
const loadingClusters = ref(false)
const loadingNodes = ref(false)
const submitting = ref(false)
// Whether the name was typed by the user; a generated name follows the selected cluster
const nameEdited = ref(false)
// Whether the replica size was set by the user; otherwise it follows the number of selected nodes
const replicaEdited = ref(false)
// Nodes of the selected cluster with the data disks requested for a new Ceph
const rows = ref<StorageNodeRow[]>([])

const selection = computed(() => summarizeAddition(rows.value))
const maxReplicaSize = computed(() =>
  Math.max(1, Math.min(MAX_REPLICA_SIZE, selection.value.nodes)),
)

const rules: FormRules = {
  clusterId: [{ required: true, message: 'Please select a cluster', trigger: 'change' }],
  name: [{ required: true, message: 'Please input storage name', trigger: 'change' }],
  type: [{ required: true, message: 'Please select a storage type', trigger: 'change' }],
  nodes: [
    {
      validator: (_rule, _value, callback) => {
        if (form.mode === 'create' && selection.value.disks === 0) {
          callback(new Error('Please give at least one data disk to the storage'))
        } else {
          callback()
        }
      },
      trigger: 'change',
    },
  ],
}

// The replica size follows the number of selected nodes until it is set by hand
watch(maxReplicaSize, (max) => {
  if (!replicaEdited.value || form.replicaSize > max) form.replicaSize = max
})

// Sequence number of the latest node request; the response of an earlier request is dropped
let nodeRequest = 0

const loadNodes = async () => {
  const request = ++nodeRequest
  rows.value = []
  loadingNodes.value = false
  if (form.mode !== 'create' || !form.clusterId) return
  try {
    loadingNodes.value = true
    const res = await getStorageNodes(form.clusterId)
    if (request === nodeRequest) rows.value = buildNodeRows(res?.items || [])
  } finally {
    if (request === nodeRequest) loadingNodes.value = false
  }
}
watch(() => form.mode, loadNodes)

const onOpen = async () => {
  Object.assign(form, createInitialForm())
  nameEdited.value = false
  replicaEdited.value = false
  nodeRequest++
  rows.value = []
  loadingNodes.value = false
  try {
    loadingClusters.value = true
    const res = await getClusters()
    clusters.value = res?.items || []
  } finally {
    loadingClusters.value = false
  }
}

const onClusterChange = (clusterId: string) => {
  if (!nameEdited.value) form.name = `${clusterId}-${form.type}`
  loadNodes()
}

const onCancel = () => {
  emit('update:visible', false)
}

const onSubmit = async () => {
  if (!formRef.value || submitting.value) return
  await formRef.value.validate()
  const ceph: CephStorageSpec = {}
  if (form.cephNamespace.trim()) ceph.namespace = form.cephNamespace.trim()
  if (form.cephName.trim()) ceph.name = form.cephName.trim()
  if (form.mode === 'create') {
    ceph.provision = { replicaSize: form.replicaSize, objectStore: form.objectStore }
  }
  try {
    submitting.value = true
    await addStorageCluster({
      name: form.name.trim(),
      clusterId: form.clusterId,
      type: form.type,
      ...(Object.keys(ceph).length ? { ceph } : {}),
      ...(form.mode === 'create' ? { nodes: toStorageNodes(rows.value) } : {}),
    })
    ElMessage({ type: 'success', message: 'Create completed' })
    emit('update:visible', false)
    emit('success')
  } finally {
    submitting.value = false
  }
}
</script>
<style scoped>
.form-hint {
  margin-left: 12px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
</style>

<template>
  <el-dialog
    :model-value="visible"
    title="Delete storage"
    width="560px"
    :close-on-click-modal="false"
    :before-close="onCancel"
    destroy-on-close
    append-to-body
    @open="onOpen"
  >
    <div class="mb-3">
      Delete storage
      <span class="storage-name">{{ storage?.storageClusterId }}</span>
      on cluster {{ storage?.clusterId }}.
    </div>
    <el-radio-group v-model="policy" class="policy-group">
      <el-radio value="Retain">
        Keep the {{ storage?.type }} cluster and its data; only the management record is removed
      </el-radio>
      <el-radio value="Destroy">Destroy the {{ storage?.type }} cluster and its data</el-radio>
    </el-radio-group>

    <template v-if="policy === 'Destroy'">
      <el-alert type="error" :closable="false" show-icon class="mt-3">
        The {{ storage?.type }} cluster is removed with its pools, filesystems, object stores and
        storage classes, and its data disks are erased. This cannot be undone. The deletion waits
        while persistent volumes or bucket claims still use the storage.
        <template v-if="storage?.ceph?.provision">
          The storage operator installed with this storage is uninstalled.
        </template>
      </el-alert>
      <div class="mt-3 mb-1">
        Type <b>{{ storage?.storageClusterId }}</b> to confirm
      </div>
      <el-input v-model="typedName" :placeholder="storage?.storageClusterId" />
    </template>

    <template #footer>
      <el-button @click="onCancel">Cancel</el-button>
      <el-button type="danger" :loading="submitting" :disabled="!confirmed" @click="onSubmit">
        {{ policy === 'Destroy' ? 'Destroy' : 'Delete' }}
      </el-button>
    </template>
  </el-dialog>
</template>

<script lang="ts" setup>
import { computed, ref } from 'vue'
import { ElMessage } from 'element-plus'
import {
  deleteStorageCluster,
  type StorageClusterItem,
  type StorageDeletionPolicy,
} from '@/services'

const props = defineProps<{
  visible: boolean
  storage?: StorageClusterItem
}>()
const emit = defineEmits(['update:visible', 'success'])

const policy = ref<StorageDeletionPolicy>('Retain')
const typedName = ref('')
const submitting = ref(false)

// Destroying needs the name of the storage typed in
const confirmed = computed(
  () =>
    !!props.storage &&
    (policy.value === 'Retain' || typedName.value === props.storage.storageClusterId),
)

const onOpen = () => {
  policy.value = 'Retain'
  typedName.value = ''
}

const onCancel = () => {
  emit('update:visible', false)
}

const onSubmit = async () => {
  if (!props.storage || !confirmed.value || submitting.value) return
  try {
    submitting.value = true
    await deleteStorageCluster(props.storage.storageClusterId, policy.value)
    ElMessage({
      type: 'success',
      message: policy.value === 'Destroy' ? 'Destroy started' : 'Delete completed',
    })
    emit('update:visible', false)
    emit('success', policy.value)
  } finally {
    submitting.value = false
  }
}
</script>
<style scoped>
.storage-name {
  color: var(--el-color-primary);
  font-weight: 600;
}
.policy-group {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
}
</style>

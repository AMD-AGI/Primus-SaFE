<template>
  <div v-loading="loading" :element-loading-text="$loadingText">
    <el-table :data="items" size="large" empty-text="No requests">
      <el-table-column label="Workspace" min-width="200">
        <template #default="{ row }">
          <div class="flex items-center gap-1">
            <router-link :to="approvalPath(row.id)" class="text-[var(--safe-primary)]">
              {{ row.workspaceName || row.workspace }}
            </router-link>
            <el-tooltip content="Copy approval link" placement="top">
              <el-icon
                class="cursor-pointer text-gray-400 hover:text-[var(--safe-primary)] transition"
                size="13"
                @click="copyLink(row)"
              >
                <CopyDocument />
              </el-icon>
            </el-tooltip>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Status" width="120">
        <template #default="{ row }">
          <el-tag :type="requestStatusTag(row.status)">{{ requestStatusLabel(row.status) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Reason" min-width="200" show-overflow-tooltip>
        <template #default="{ row }">{{ row.reason || '-' }}</template>
      </el-table-column>
      <el-table-column label="Decision" min-width="200" show-overflow-tooltip>
        <template #default="{ row }">
          <template v-if="row.decidedByName || row.decidedBy || row.decisionComment">
            <span>{{ row.decidedByName || row.decidedBy || '-' }}</span>
            <span v-if="row.decisionComment" class="ml-1 text-gray-400">{{
              row.decisionComment
            }}</span>
          </template>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column label="Creation Time" width="180">
        <template #default="{ row }">{{ formatTimeStr(row.creationTime) }}</template>
      </el-table-column>
      <el-table-column v-if="hasPending" label="Actions" width="90" fixed="right">
        <template #default="{ row }">
          <el-tooltip v-if="isPendingRequest(row.status)" content="Cancel request" placement="top">
            <el-button
              circle
              size="default"
              class="btn-danger-plain"
              :icon="Close"
              @click="onCancel(row)"
            />
          </el-tooltip>
        </template>
      </el-table-column>
    </el-table>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Close, CopyDocument } from '@element-plus/icons-vue'
import {
  cancelWorkspaceAccessRequest,
  listWorkspaceAccessRequests,
  type WorkspaceAccessRequest,
} from '@/services'
import { copyText, formatTimeStr } from '@/utils'
import {
  approvalLink,
  approvalPath,
  isPendingRequest,
  requestStatusLabel,
  requestStatusTag,
} from '@/utils/workspaceAccess'

const loading = ref(false)
const items = ref<WorkspaceAccessRequest[]>([])

// The Actions column holds only Cancel, so it is shown only while a request can be cancelled.
const hasPending = computed(() => items.value.some((r) => isPendingRequest(r.status)))

// Loads the caller's own requests.
const load = async () => {
  loading.value = true
  try {
    const res = await listWorkspaceAccessRequests('mine')
    items.value = res?.items ?? []
  } finally {
    loading.value = false
  }
}

// Copies the approval link of a request.
const copyLink = (req: WorkspaceAccessRequest) => copyText(approvalLink(req, location.origin))

// Withdraws a pending request after confirmation.
const onCancel = async (req: WorkspaceAccessRequest) => {
  const ok = await ElMessageBox.confirm(
    `Cancel your request for workspace ${req.workspaceName || req.workspace}?`,
    'Cancel request',
    { confirmButtonText: 'Cancel request', cancelButtonText: 'Keep', type: 'warning' },
  ).then(
    () => true,
    () => false,
  )
  if (!ok) return
  try {
    await cancelWorkspaceAccessRequest(req.id)
    ElMessage.success('Request cancelled.')
  } catch (err) {
    console.error(err)
  }
  await load()
}

defineExpose({ load })

onMounted(() => {
  void load()
})
</script>

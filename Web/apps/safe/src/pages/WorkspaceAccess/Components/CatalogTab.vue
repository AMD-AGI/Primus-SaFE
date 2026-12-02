<template>
  <div v-loading="loading" :element-loading-text="$loadingText">
    <el-table :data="items" size="large" empty-text="No workspace accepts access requests">
      <el-table-column label="Workspace" min-width="200">
        <template #default="{ row }">
          <div class="font-500">{{ row.workspaceName || row.workspaceId }}</div>
          <div v-if="row.workspaceName" class="text-[12px] text-gray-400">
            {{ row.workspaceId }}
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Teams" min-width="180">
        <template #default="{ row }">
          <div v-if="row.teams?.length" class="flex flex-wrap gap-x-3">
            <el-tooltip
              v-for="t in row.teams"
              :key="t.id"
              :content="teamLink(t.id) ? 'Join this team in Identity' : t.id"
              placement="top"
            >
              <el-link
                v-if="teamLink(t.id)"
                type="primary"
                :underline="false"
                :href="teamLink(t.id)"
                target="_blank"
                rel="noopener"
              >
                {{ t.displayName || t.id }}
                <el-icon class="ml-0.5"><TopRight /></el-icon>
              </el-link>
              <span v-else>{{ t.displayName || t.id }}</span>
            </el-tooltip>
          </div>
          <span v-else>-</span>
        </template>
      </el-table-column>
      <el-table-column label="Managers" min-width="180">
        <template #default="{ row }">
          <UserAvatarGroup :users="row.managers ?? []" />
        </template>
      </el-table-column>
      <el-table-column label="Description" min-width="200" show-overflow-tooltip>
        <template #default="{ row }">
          <span class="text-gray-400">{{ row.description || '-' }}</span>
        </template>
      </el-table-column>
      <el-table-column label="Access" width="130" fixed="right">
        <template #default="{ row }">
          <el-tag v-if="row.myStatus === 'member'" type="success">Granted</el-tag>
          <router-link
            v-else-if="row.myStatus === 'pending' && row.pendingRequestId"
            :to="approvalPath(row.pendingRequestId)"
          >
            <el-tag type="warning" class="cursor-pointer">Pending</el-tag>
          </router-link>
          <el-tag v-else-if="row.myStatus === 'pending'" type="warning">Pending</el-tag>
          <el-button v-else type="primary" plain size="small" @click="openDialog(row)">
            Request
          </el-button>
        </template>
      </el-table-column>
    </el-table>
  </div>

  <RequestDialog v-model:visible="dialogVisible" :workspace="selected" @submitted="load" />
</template>

<script lang="ts" setup>
import { onMounted, ref } from 'vue'
import { TopRight } from '@element-plus/icons-vue'
import UserAvatarGroup from '@/components/Base/UserAvatarGroup.vue'
import { getWorkspaceCatalog, type CatalogWorkspace } from '@/services'
import { useUserStore } from '@/stores/user'
import { teamUrl } from '@/utils/identityConsole'
import { approvalPath } from '@/utils/workspaceAccess'
import RequestDialog from './RequestDialog.vue'

const userStore = useUserStore()

const loading = ref(false)
const items = ref<CatalogWorkspace[]>([])
const dialogVisible = ref(false)
const selected = ref<CatalogWorkspace | null>(null)

// Link to the team page of the identity console, empty when no console address is set.
const teamLink = (id: string) => teamUrl(userStore.envs?.identityConsoleUrl, id)

// Loads the catalog of workspaces that accept access requests.
const load = async () => {
  loading.value = true
  try {
    const res = await getWorkspaceCatalog()
    items.value = res?.items ?? []
  } finally {
    loading.value = false
  }
}

// Opens the request dialog for a workspace.
const openDialog = (ws: CatalogWorkspace) => {
  selected.value = ws
  dialogVisible.value = true
}

defineExpose({ load })

onMounted(() => {
  void load()
})
</script>

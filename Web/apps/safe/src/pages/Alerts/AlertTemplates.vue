<template>
  <AlertTableLayout
    v-model:page="page"
    v-model:page-size="pageSize"
    :total="totalCount"
    :create-label="userStore.isManager ? 'New Template' : undefined"
    @create="openDrawer()"
    @refresh="load"
    @current-change="load"
    @size-change="reload"
  >
    <el-table
      :data="rows"
      height="100%"
      size="large"
      v-loading="loading"
      :element-loading-text="$loadingText"
    >
      <el-table-column label="Name" min-width="180">
        <template #default="{ row }">
          <el-link type="primary" @click="openDrawer(row)">{{ row.name }}</el-link>
        </template>
      </el-table-column>
      <el-table-column label="Channel Type" prop="channelType" width="130" />
      <el-table-column label="Format" prop="format" width="100" />
      <el-table-column label="Used By" min-width="220" show-overflow-tooltip>
        <template #default="{ row }">{{ row.references?.join(', ') || '-' }}</template>
      </el-table-column>
      <el-table-column label="Created" width="170">
        <template #default="{ row }">{{ formatTimeStr(row.creationTime) }}</template>
      </el-table-column>
      <el-table-column v-if="userStore.isManager" label="Actions" width="120" fixed="right">
        <template #default="{ row }">
          <div class="flex items-center">
            <el-tooltip content="Edit" placement="top">
              <el-button circle class="btn-primary-plain" :icon="Edit" @click="openDrawer(row)" />
            </el-tooltip>
            <el-tooltip content="Delete" placement="top">
              <el-button circle class="btn-danger-plain" :icon="Delete" @click="onDelete(row)" />
            </el-tooltip>
          </div>
        </template>
      </el-table-column>
    </el-table>
  </AlertTableLayout>

  <TemplateDrawer v-model="drawerVisible" :template="editing" @saved="load" />
</template>

<script lang="ts" setup>
import { onMounted, ref } from 'vue'
import { Delete, Edit } from '@element-plus/icons-vue'
import { deleteTemplate, listTemplates } from '@/services/alert'
import type { NotificationTemplate } from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { formatTimeStr } from '@/utils'
import AlertTableLayout from './Components/AlertTableLayout.vue'
import TemplateDrawer from './Components/TemplateDrawer.vue'
import { confirmDelete } from './confirmDelete'

const userStore = useUserStore()

const rows = ref<NotificationTemplate[]>([])
const totalCount = ref(0)
const loading = ref(false)
const page = ref(1)
const pageSize = ref(50)

const drawerVisible = ref(false)
const editing = ref<NotificationTemplate>()

let seq = 0
async function load() {
  const id = ++seq
  loading.value = true
  try {
    const res = await listTemplates({
      limit: pageSize.value,
      offset: (page.value - 1) * pageSize.value,
    })
    if (id !== seq) return
    rows.value = res.items ?? []
    totalCount.value = res.totalCount
  } finally {
    if (id === seq) loading.value = false
  }
}

function reload() {
  page.value = 1
  load()
}

const openDrawer = (row?: NotificationTemplate) => {
  editing.value = row
  drawerVisible.value = true
}

const onDelete = async (row: NotificationTemplate) => {
  if (await confirmDelete('template', row.name, () => deleteTemplate(row.name))) load()
}

onMounted(load)

defineOptions({
  name: 'AlertTemplatesPage',
})
</script>

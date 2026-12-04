<template>
  <div class="flex items-end justify-between gap-4">
    <div>
      <el-text class="block textx-18 font-500" tag="b">Addon Suites</el-text>
      <el-text type="info" size="small">
        Data-plane services installed together on a set of clusters. Suites are managed outside the
        console.
      </el-text>
    </div>
    <el-select
      v-model="clusterFilter"
      placeholder="All clusters"
      clearable
      filterable
      class="w-56 shrink-0"
      @change="fetchData"
    >
      <el-option
        v-for="c in clusterStore.items"
        :key="c.clusterId"
        :label="c.clusterId"
        :value="c.clusterId"
      />
    </el-select>
  </div>
  <el-card class="mt-6 safe-card" shadow="never">
    <el-table
      :height="'calc(100vh / var(--zoom) - 215px)'"
      :data="rows"
      size="large"
      v-loading="loading"
      :element-loading-text="$loadingText"
      @row-click="(row: AddonSuiteItem) => goDetail(row.name)"
      row-class-name="cursor-pointer"
    >
      <el-table-column label="Suite" min-width="260">
        <template #default="{ row }">
          <div class="flex flex-col items-start gap-1">
            <div class="flex items-center gap-2">
              <el-link type="primary" class="font-medium">{{ row.name }}</el-link>
              <el-tag v-if="row.paused" type="info" size="small" effect="plain">Paused</el-tag>
            </div>
            <el-tooltip :content="row.services.join(', ')" placement="bottom-start">
              <span class="text-[12px] text-[var(--el-text-color-secondary)]">
                {{ row.namespace }} · {{ row.services.length }} services
              </span>
            </el-tooltip>
          </div>
        </template>
      </el-table-column>
      <el-table-column :label="clusterFilter ? `On ${clusterFilter}` : 'Clusters'" min-width="320">
        <template #default="{ row }">
          <SuiteProgressBar
            :phases="row.clusterPhases"
            :total="row.clusterCount"
            class="max-w-90"
          />
        </template>
      </el-table-column>
      <el-table-column label="Creation Time" min-width="170">
        <template #default="{ row }">
          <span class="text-[var(--el-text-color-secondary)]">
            {{ formatTimeStr(row.creationTime) }}
          </span>
        </template>
      </el-table-column>
    </el-table>
  </el-card>
</template>
<script lang="ts" setup>
import { ref, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { getAddonSuites, type AddonSuiteItem } from '@/services'
import { useClusterStore } from '@/stores/cluster'
import { formatTimeStr } from '@/utils'
import SuiteProgressBar from './Components/SuiteProgressBar.vue'

const router = useRouter()
const clusterStore = useClusterStore()
const loading = ref(false)
const rows = ref<AddonSuiteItem[]>([])
const clusterFilter = ref('')

const fetchData = async () => {
  loading.value = true
  try {
    const res = await getAddonSuites(
      clusterFilter.value ? { cluster: clusterFilter.value } : undefined,
    )
    rows.value = res.items || []
  } finally {
    loading.value = false
  }
}

const goDetail = (name: string) => router.push({ path: '/addon-suites/detail', query: { name } })

onMounted(fetchData)
defineOptions({
  name: 'AddonSuitesPage',
})
</script>

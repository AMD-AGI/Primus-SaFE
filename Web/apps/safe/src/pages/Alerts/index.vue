<template>
  <div class="flex h-full flex-col">
    <div class="shrink-0">
      <el-text class="block fs-title font-500" tag="b">Alerts</el-text>
      <el-tabs :model-value="route.name" class="mt-4" @tab-change="openTab">
        <el-tab-pane v-for="t in tabs" :key="t.name" :label="t.label" :name="t.name" />
      </el-tabs>
    </div>
    <div class="min-h-0 flex-1">
      <router-view />
    </div>
  </div>
</template>

<script lang="ts" setup>
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import type { TabPaneName } from 'element-plus'
import { useUserStore } from '@/stores/user'

const route = useRoute()
const router = useRouter()
const userStore = useUserStore()

// The tabs are the child routes of /alerts; the system administrators' ones are hidden from others.
const tabs = computed(() =>
  (route.matched.find((r) => r.path === '/alerts')?.children ?? [])
    .filter((r) => !r.meta?.requiresSystemAdmin || userStore.hasManagerAccess)
    .map((r) => ({ name: String(r.name), label: String(r.meta?.tab) })),
)

const openTab = (name: TabPaneName) => router.push({ name: String(name) })

defineOptions({
  name: 'AlertsPage',
})
</script>

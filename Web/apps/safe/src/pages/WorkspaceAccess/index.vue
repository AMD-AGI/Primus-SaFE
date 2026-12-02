<template>
  <div>
    <el-text class="block textx-18 font-500" tag="b">Access Requests</el-text>
    <el-card class="safe-card mt-4" shadow="never">
      <div class="relative">
        <div class="tab-extra">
          <el-link
            v-if="tab === 'mine' && teamRequestsLink"
            type="primary"
            :underline="false"
            :href="teamRequestsLink"
            target="_blank"
            rel="noopener"
          >
            Team join requests<el-icon class="ml-0.5"><TopRight /></el-icon>
          </el-link>
          <el-tooltip content="Refresh" placement="top">
            <el-button circle size="small" :icon="Refresh" @click="current?.load()" />
          </el-tooltip>
        </div>
        <el-tabs :model-value="tab" @update:model-value="onTabChange">
          <el-tab-pane label="Workspaces" name="catalog">
            <CatalogTab v-if="tab === 'catalog'" ref="current" />
          </el-tab-pane>
          <el-tab-pane label="My Requests" name="mine">
            <MyRequestsTab v-if="tab === 'mine'" ref="current" />
          </el-tab-pane>
        </el-tabs>
      </div>
    </el-card>
  </div>
</template>

<script lang="ts" setup>
import { computed, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Refresh, TopRight } from '@element-plus/icons-vue'
import { useUserStore } from '@/stores/user'
import { teamRequestsUrl } from '@/utils/identityConsole'
import CatalogTab from './Components/CatalogTab.vue'
import MyRequestsTab from './Components/MyRequestsTab.vue'

const route = useRoute()
const router = useRouter()
const userStore = useUserStore()

// The open tab; the toolbar's Refresh reloads it.
const current = ref<{ load: () => Promise<void> } | null>(null)

// The caller's team join requests in the identity console, empty when no console address is set.
const teamRequestsLink = computed(() => teamRequestsUrl(userStore.envs?.identityConsoleUrl))

// The open tab is kept in the query so a link can open "My requests" directly.
const tab = computed(() => (route.query.tab === 'mine' ? 'mine' : 'catalog'))

// Switches the tab by rewriting the query.
const onTabChange = (name: string | number) => {
  router.replace({ query: { ...route.query, tab: name === 'mine' ? 'mine' : undefined } })
}
defineOptions({
  name: 'WorkspaceAccessPage',
})
</script>

<style scoped>
/* Sits on the right end of the tab bar, above the tab line. */
.tab-extra {
  position: absolute;
  top: 0;
  right: 0;
  z-index: 1;
  display: flex;
  align-items: center;
  gap: 12px;
  height: 40px;
  padding-bottom: 8px;
}
</style>

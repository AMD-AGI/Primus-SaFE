<template>
  <el-popover
    placement="top-start"
    trigger="hover"
    :width="360"
    popper-class="user-popover"
    :offset="8"
  >
    <template #reference>
      <el-button class="user-card-btn w-full !h-auto !p-3 !justify-between" text>
        <div class="flex items-center gap-3 overflow-hidden">
          <el-badge :is-dot="waiting > 0" :offset="[-2, 2]">
            <UserAvatar :name="displayName" :avatar-url="store.profile?.avatarUrl" :size="32" />
          </el-badge>
          <div class="flex-1 min-w-0 text-left">
            <div class="name ellipsis" :title="displayName">{{ displayName }}</div>
            <div class="subtle ellipsis" :title="roleDisplayText">
              {{ roleDisplayText }}
            </div>
          </div>
        </div>
      </el-button>
    </template>

    <!-- Popover content -->
    <div class="space-y-3">
      <!-- Header: avatar + name + logout -->
      <div class="flex justify-between items-center">
        <div class="flex items-center gap-3">
          <UserAvatar :name="displayName" :avatar-url="store.profile?.avatarUrl" :size="40" />
          <div>
            <div class="name">{{ displayName }}</div>
            <div class="subtle">{{ emailText || '—' }}</div>
          </div>
        </div>

        <div v-if="store.userId">
          <el-button size="small" type="danger" plain @click="onLogout">Logout</el-button>
        </div>
        <el-button size="small" type="primary" plain @click="router.push('/login')" v-else>
          Login
        </el-button>
      </div>

      <el-divider style="margin: 6px 0" v-if="store.userId" />

      <!-- Details -->
      <div class="grid grid-cols-[96px,1fr] gap-y-2 text-sm" v-if="store.userId">
        <div class="key">
          User ID
          <div class="val font-mono break-all">{{ store.userId || '—' }}</div>
        </div>

        <div class="key">
          Email
          <div class="val truncate" :title="emailText">{{ emailText || '—' }}</div>
        </div>

        <div class="key">
          Creation
          <div class="val">{{ formatTimeStr(store.profile?.creationTime) }}</div>
        </div>

        <div class="key">
          Role
          <div class="val">{{ store.displayRole }}</div>
        </div>
      </div>

      <div v-if="store.userId" class="pt-1">
        <el-divider style="margin: 6px 0" />
        <nav class="account-links">
          <button
            v-for="page in pages"
            :key="page.index"
            type="button"
            class="account-link"
            @click="router.push(page.index)"
          >
            <el-icon class="account-link__icon"><component :is="page.elIcon" /></el-icon>
            <span>{{ page.name }}</span>
            <span v-if="counts[page.index]" class="waiting-count">{{ counts[page.index] }}</span>
          </button>
        </nav>
      </div>
    </div>
  </el-popover>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useUserStore } from '@/stores/user'
import { ElMessageBox, ElMessage } from 'element-plus'
import { formatTimeStr } from '@/utils'
import type { MenuEntry } from '@/components/layout/consoleMenu'
import UserAvatar from './UserAvatar.vue'

// The person's own pages, and what waits on them, such as access requests to decide.
const props = defineProps<{
  pages: MenuEntry[]
  counts: Record<string, number>
}>()
const waiting = computed(() =>
  props.pages.reduce((sum, page) => sum + (props.counts[page.index] ?? 0), 0),
)

const store = useUserStore()
const router = useRouter()
const route = useRoute()

const displayName = computed(
  () => (store.profile as any)?.name || (store.profile as any)?.username || store.userId || 'Guest',
)
const emailText = computed(() => (store.profile as any)?.email || '')

const roleDisplayText = computed(() => {
  const role = store.displayRole
  const roleMap: Record<string, string> = {
    'system-admin': 'sys-admin',
    'system-admin-readonly': 'sys-admin (ro)',
    'workspace-admin': 'ws-admin',
  }
  return roleMap[role] || role
})

async function onLogout() {
  ElMessageBox.confirm('Confirm sign out? You will be redirected to the sign-in page.', 'Warning', {
    confirmButtonText: 'OK',
    cancelButtonText: 'Cancel',
    type: 'warning',
  }).then(async () => {
    try {
      await store.logout()
    } catch {
      // The browser may still hold a working session: say so instead of reporting a sign-out.
      ElMessage({ type: 'error', message: 'Sign-out failed. Please try again.' })
      return
    }
    // The next sign-in comes back to the page signed out from.
    router.replace({ path: '/login', query: { redirect: route.fullPath } })
    ElMessage({ type: 'success', message: 'Logout completed' })
  })
}
</script>

<style scoped>
/* The person's own pages, one per line like a menu. */
.account-links {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.account-link {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  height: 34px;
  padding: 0 8px;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--el-text-color-regular);
  font-size: 14px;
  text-align: left;
  cursor: pointer;
}
.account-link:hover {
  background: color-mix(in srgb, var(--safe-primary) 10%, transparent);
  color: var(--safe-primary);
}
.account-link__icon {
  color: var(--el-text-color-secondary);
}
.account-link:hover .account-link__icon {
  color: inherit;
}
.waiting-count {
  margin-left: auto;
  padding: 0 6px;
  border-radius: 999px;
  background: color-mix(in srgb, var(--el-color-danger) 16%, transparent);
  color: var(--el-color-danger);
  font-size: 11px;
  font-weight: 600;
  line-height: 16px;
}
.user-card-btn {
  --card-bg: var(--el-bg-color);
  --card-border: var(--el-border-color);
  --card-hover: var(--el-fill-color-light);
  width: 100%;
  border-radius: 14px;
  border: 1px solid var(--card-border);
  background: var(--card-bg);
  justify-content: space-between;
  overflow: hidden;
}
.user-card-btn:hover {
  background: var(--card-hover);
}
.ellipsis {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.name {
  font-weight: 700;
  color: var(--el-text-color-primary);
  line-height: 15px;
}
.subtle {
  font-size: 12px;
  color: var(--el-text-color-secondary);
}

:global(.user-popover) {
  --el-popover-padding: 12px;
}
.key {
  color: var(--el-text-color-secondary);
  display: flex;
}
.val {
  color: var(--el-text-color-primary);
  margin-left: 10px;
}
</style>

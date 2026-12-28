<template>
  <aside class="h-full flex flex-col" style="border-right: 1px solid var(--el-menu-border-color)">
    <!-- Title -->
    <div class="flex items-center justify-between mt-8 mb-4 px-4">
      <router-link to="/home" title="Homepage" class="logo-link flex">
        <img class="app-logo" :src="isDark ? '/logo_w.png' : '/logo_b.png'" alt="Primus SaFE" />
      </router-link>
      <button
        class="theme-toggle"
        :title="isDark ? 'Switch to light mode' : 'Switch to dark mode'"
        @click="toggleDark()"
      >
        <el-icon :size="18">
          <component :is="isDark ? Moon : Sunny" />
        </el-icon>
      </button>
    </div>
    <div v-if="shownView === 'admin'" class="admin-header px-4 pb-2">
      <button type="button" class="theme-toggle" title="Back to console" @click="openView('user')">
        <el-icon :size="16"><Back /></el-icon>
      </button>
      <div class="flex flex-col items-start gap-1">
        <span class="admin-header__title">Admin console</span>
        <el-tag
          v-if="readOnly"
          size="small"
          type="info"
          round
          title="Your role may look at the platform but not change it"
        >
          Read-only
        </el-tag>
      </div>
    </div>
    <!-- Search (pinned above the scroll area) -->
    <div class="menu-search px-5 pt-1 pb-2">
      <el-input
        v-model="searchQuery"
        clearable
        placeholder="Search menu"
        :prefix-icon="Search"
      />
    </div>
    <!-- Middle: menu tree + search-results overlay -->
    <div class="menu-body flex-1 relative overflow-hidden">
      <!-- Menu tree stays mounted & displayed so el-menu keeps its layout width -->
      <div class="menu-scroll absolute inset-0 overflow-y-auto">
      <el-menu
        :key="shownView"
        ref="menuRef"
        class="ws-menu relative flex-1 overflow-y-auto p-2"
        :ellipsis="false"
        :default-active="activeMenu"
        router
        active-text-color="var(--safe-primary)"
        :default-openeds="defaultOpeneds"
        style="border: none"
        @open="handleMenuOpen"
      >
        <el-menu-item-group title="Workspace">
          <div class="p-x-3 p-y-2">
            <WorkspaceSelect />
          </div>
        </el-menu-item-group>
        <template v-for="section in shownSections" :key="section.index">
          <el-sub-menu
            v-if="section.title"
            :index="section.index"
            class="nav-section"
            :class="{ 'workload-menu': section.index === WORKLOADS }"
          >
            <template #title>
              <span class="nav-section-label">{{ section.title }}</span>
            </template>
            <MenuItem v-for="item in section.items" :key="item.index" :item="item" />
          </el-sub-menu>
          <template v-else>
            <MenuItem v-for="item in section.items" :key="item.index" :item="item" />
          </template>
        </template>
      </el-menu>
      </div>
      <!-- Search results overlay (covers the tree while typing) -->
      <div
        v-if="isSearching"
        class="menu-search-results absolute inset-0 overflow-y-auto px-2 py-2"
      >
        <button
          v-for="r in filteredResults"
          :key="r.path"
          type="button"
          class="menu-search-item"
          :class="{ 'is-active': r.path === route.fullPath }"
          @click="goResult(r.path)"
        >
          <span class="menu-search-item__name">{{ r.name }}</span>
          <span v-if="r.section" class="menu-search-item__section">{{ r.section }}</span>
        </button>
        <div v-if="!filteredResults.length" class="menu-search-empty">No matches</div>
      </div>
    </div>

    <div v-if="hasAdminView && shownView === 'user'" class="px-2 pb-2">
      <button type="button" class="admin-entry" @click="openView('admin')">
        <el-icon :size="16"><Setting /></el-icon>
        <span>Admin console</span>
        <el-icon class="admin-entry__arrow" :size="14"><ArrowRight /></el-icon>
      </button>
    </div>

    <!-- User info section -->
    <div
      class="user-footer px-2 py-3 border-t border-[var(--el-border-color)] bg-[var(--safe-bg)] z-10"
    >
      <UserInfo />
    </div>
  </aside>
</template>

<script setup lang="ts">
import { computed, nextTick, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import WorkspaceSelect from '../Base/WorkspaceSelect.vue'
import UserInfo from '../Base/UserInfo.vue'
import { ArrowRight, Back, Moon, Search, Setting, Sunny } from '@element-plus/icons-vue'

import { toggleDark } from '@/composables'
import { useUserStore } from '@/stores/user'
import MenuItem from './MenuItem.vue'
import { useDark } from '@vueuse/core'
import {
  landingPage,
  useConsoleMenu,
  viewOfPage,
  type ConsoleView,
  type MenuEntry,
  type MenuSection,
} from './consoleMenu'

const isDark = useDark()
const route = useRoute()
const router = useRouter()
const menuRef = ref()

// A page under a menu entry names the entry in its route's `meta.menu`.
const activeMenu = computed(() =>
  typeof route.meta.menu === 'string' ? route.meta.menu : route.path,
)

const { hasAdminView, menu } = useConsoleMenu()
const userStore = useUserStore()
// A read-only system admin sees the Admin console with its changes disabled.
const readOnly = computed(() => userStore.isReadonlyManager && !userStore.isManager)

// Not stored: a visit starts in the User view unless the page it opens is in the Admin view.
const view = ref<ConsoleView>('user')
const shownView = computed<ConsoleView>(() => (hasAdminView.value ? view.value : 'user'))
const shownSections = computed<MenuSection[]>(() => menu.value[shownView.value])

// The page each view showed last in this visit, which moving back to the view opens again.
const lastPage = reactive<Partial<Record<ConsoleView, string>>>({})
watch(
  [() => route.fullPath, activeMenu, menu],
  ([fullPath, path, current]) => {
    view.value = viewOfPage(path, view.value, current)
    lastPage[shownView.value] = fullPath
  },
  { immediate: true },
)
// A page that neither view lists, such as a detail page, keeps the view it opens in, so the view
// changes before the page opens, and changes back if the navigation is refused.
const openView = async (target: ConsoleView) => {
  const page = lastPage[target] ?? landingPage(target, menu.value)
  if (!page) return
  const from = view.value
  view.value = target
  if (page !== route.fullPath && (await router.push(page))) view.value = from
}

// Workload type groups: only the one holding the current page stays open.
const WORKLOADS = 'workloads'
const workloadGroups = computed<MenuEntry[]>(
  () =>
    menu.value.user
      .find((section) => section.index === WORKLOADS)
      ?.items.filter((item) => item.children?.length) ?? [],
)
const activeWorkloadGroup = computed(
  () =>
    workloadGroups.value.find((group) =>
      group.children!.some((child) => route.path.startsWith(child.index)),
    )?.index,
)
const defaultOpeneds = computed(() =>
  shownView.value === 'admin'
    ? shownSections.value.map((section) => section.index)
    : [WORKLOADS, 'artifacts', ...(activeWorkloadGroup.value ? [activeWorkloadGroup.value] : [])],
)

const syncOpenWorkloadGroup = async () => {
  await nextTick()
  const currentGroup = activeWorkloadGroup.value
  workloadGroups.value.forEach(({ index }) => {
    if (index === currentGroup) {
      menuRef.value?.open(index)
      return
    }
    menuRef.value?.close(index)
  })
}

const handleMenuOpen = (index: string) => {
  const groups = workloadGroups.value.map((group) => group.index)
  if (!groups.includes(index)) return
  groups.forEach((groupIndex) => {
    if (groupIndex !== index) menuRef.value?.close(groupIndex)
  })
}

watch(() => route.path, syncOpenWorkloadGroup, { immediate: true })

// --- Menu search (real-time filter) over every page in either view ---
const searchQuery = ref('')
const isSearching = computed(() => searchQuery.value.trim().length > 0)

interface FlatNavItem {
  name: string
  path: string
  section: string
}

const flattenNav = (items: MenuEntry[], section: string, parent = ''): FlatNavItem[] =>
  items.flatMap((item) => {
    const name = parent ? `${parent} · ${item.name}` : item.name
    if (item.children?.length) return flattenNav(item.children, section, name)
    return item.index.startsWith('/') ? [{ name, path: item.index, section }] : []
  })

const searchIndex = computed<FlatNavItem[]>(() =>
  [...menu.value.user, ...menu.value.admin].flatMap((section) =>
    flattenNav(section.items, section.title ?? ''),
  ),
)

const filteredResults = computed<FlatNavItem[]>(() => {
  const q = searchQuery.value.trim().toLowerCase()
  if (!q) return []
  const seen = new Set<string>()
  return searchIndex.value.filter((item) => {
    if (seen.has(item.path)) return false
    const hit = item.name.toLowerCase().includes(q) || item.section.toLowerCase().includes(q)
    if (hit) seen.add(item.path)
    return hit
  })
})

const goResult = (path: string) => {
  searchQuery.value = ''
  if (path !== route.fullPath) router.push(path)
}
</script>
<style scoped>
/* Static section labels (Workspace / Workloads / Artifacts / ...) — passive,
   uppercase and muted so they read as dividers, not clickable nav items. */
.el-menu :deep(.el-menu-item-group__title) {
  color: var(--safe-primary) !important;
  font-weight: 600 !important;
  font-size: 12px;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  padding: 6px 20px 4px;
  line-height: 1.4;
  height: auto;
  margin-top: 6px;
}

/* Nested sub-menu icon should not be blue when inactive */
.el-menu :deep(.el-sub-menu .el-sub-menu__title .menu-icon) {
  filter: none !important;
}
.menu-icon {
  width: 18px;
  height: 18px;
  margin-right: 6px;
  vertical-align: middle;
}
.menu-scroll {
  overscroll-behavior: contain;
}

/* --- Menu search --- */
/* Sidebar search: self-contained soft-filled look (independent of global inputs). */
.menu-search :deep(.el-input__wrapper) {
  background: color-mix(in srgb, var(--el-text-color-secondary) 8%, transparent) !important;
  border: 1px solid transparent !important;
  border-radius: 8px;
  box-shadow: none !important;
}
.menu-search :deep(.el-input__wrapper:hover) {
  background: color-mix(in srgb, var(--el-text-color-secondary) 12%, transparent) !important;
}
.menu-search :deep(.el-input__wrapper.is-focus) {
  border-color: transparent !important;
  box-shadow: 0 0 0 2px color-mix(in srgb, var(--safe-primary) 20%, transparent) !important;
}

.menu-search-results {
  display: flex;
  flex-direction: column;
  gap: 2px;
  z-index: 5;
  background: var(--safe-bg);
}
.menu-search-item {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  width: 100%;
  padding: 7px 12px;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--el-menu-text-color);
  font-size: 14px;
  text-align: left;
  cursor: pointer;
}
.menu-search-item:hover {
  background: color-mix(in srgb, var(--safe-primary) 8%, transparent);
}
.menu-search-item.is-active {
  color: var(--safe-primary);
  background: color-mix(in srgb, var(--safe-primary) 12%, transparent);
}
.menu-search-item__name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.menu-search-item__section {
  flex-shrink: 0;
  font-size: 11px;
  letter-spacing: 0.04em;
  text-transform: uppercase;
  color: var(--el-text-color-secondary);
}
.menu-search-empty {
  padding: 12px;
  text-align: center;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.app-logo {
  height: 50px;
  width: auto;
  object-fit: contain;
  transition:
    filter 0.3s ease,
    opacity 0.3s ease;
}
.app-logo {
  transition: opacity 0.25s ease-in-out;
}
.dark .app-logo {
  opacity: 0.9;
}
.theme-toggle {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  flex-shrink: 0;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--el-text-color-regular);
  cursor: pointer;
  transition:
    background 0.16s ease,
    color 0.16s ease;
}
.theme-toggle:hover {
  background: color-mix(in srgb, var(--el-text-color-secondary) 10%, transparent);
  color: var(--safe-primary);
}

/* The logo leads to the Homepage without the padding and hover colour of a text link. */
.logo-link,
.logo-link:hover {
  padding: 0;
  background: transparent;
}

/* The Admin console names itself in the style of the section labels below it. */
.admin-header {
  display: flex;
  align-items: center;
  gap: 6px;
}
.admin-header__title {
  color: var(--safe-primary);
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  white-space: nowrap;
}

/* The way into the Admin console sits below the menu, shaped like its entries. */
.admin-entry {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  height: 40px;
  padding: 0 12px;
  border: none;
  border-radius: 8px;
  background: transparent;
  color: var(--el-menu-text-color);
  font-size: 14px;
  cursor: pointer;
}
.admin-entry:hover {
  background: color-mix(in srgb, var(--safe-primary) 8%, transparent);
  color: var(--safe-primary);
}
.admin-entry__arrow {
  margin-left: auto;
  color: var(--el-text-color-secondary);
}
</style>
<style>
/* Menu active rounded rectangle */
.ws-menu .el-menu-item,
.ws-menu .el-sub-menu .el-menu-item {
  margin: 4px 8px;
  border-radius: 8px;
}
/* Also add border-radius and spacing to first-level sub-menu titles */
.ws-menu > .el-sub-menu > .el-sub-menu__title {
  margin: 4px 8px;
  border-radius: 8px;
}

/* Top-level section headers: passive uppercase dividers, clearly distinct
   from the icon-bearing nav items they group, but still collapsible.
   Kept compact (short row, no big highlight) so the collapsed menu stays dense. */
.ws-menu > .el-sub-menu.nav-section > .el-sub-menu__title {
  height: 40px !important;
  line-height: 40px !important;
  margin: 4px 8px !important;
  padding: 0 12px !important;
  color: var(--safe-primary) !important;
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.06em;
  text-transform: uppercase;
  border-radius: 8px;
}
/* No big card background in any state — a section label is not a nav target. */
.ws-menu > .el-sub-menu.nav-section > .el-sub-menu__title,
.ws-menu > .el-sub-menu.nav-section.is-active > .el-sub-menu__title,
.ws-menu > .el-sub-menu.nav-section.is-opened > .el-sub-menu__title {
  background: transparent !important;
}
.ws-menu > .el-sub-menu.nav-section > .el-sub-menu__title:hover {
  background: color-mix(in srgb, var(--el-text-color-secondary) 8%, transparent) !important;
}
.ws-menu > .el-sub-menu.nav-section > .el-sub-menu__title .nav-section-label {
  color: inherit !important;
}
.ws-menu > .el-sub-menu.nav-section > .el-sub-menu__title .el-sub-menu__icon-arrow {
  right: 10px;
  font-size: 12px;
  color: color-mix(in srgb, var(--safe-primary) 65%, transparent);
}

/* Nested sub-menu titles (e.g. Catalog) also get rounded corners and spacing */
.ws-menu .el-sub-menu .el-sub-menu__title {
  margin: 4px 8px;
  border-radius: 8px;
}

/* Workload type groups stay lighter than route leaves. */
.ws-menu .workload-menu .menu-branch > .el-sub-menu__title {
  margin: 4px 8px;
  padding-left: 20px !important;
  color: var(--el-menu-text-color);
  border-radius: 8px;
}

.ws-menu .workload-menu .menu-branch.is-opened > .el-sub-menu__title {
  background: transparent;
}

.ws-menu .workload-menu .menu-branch.is-active > .el-sub-menu__title {
  color: var(--el-menu-text-color);
  background: transparent;
}

.ws-menu .workload-menu .menu-branch.is-active.is-opened > .el-sub-menu__title {
  background: transparent;
}

.ws-menu .workload-menu .menu-branch.is-opened > .el-sub-menu__title .el-sub-menu__icon-arrow {
  color: var(--safe-primary);
}

.ws-menu .workload-menu .menu-branch > .el-menu {
  position: relative;
  margin: 2px 0 10px;
}

/* Nested items under a first-level branch stay text-only (dot/indent, no icon). */
.ws-menu .workload-menu .menu-branch > .el-menu .menu-icon {
  display: none !important;
}

.ws-menu .workload-menu .menu-branch > .el-menu::before {
  content: '';
  position: absolute;
  top: 6px;
  bottom: 6px;
  left: 36px;
  width: 1px;
  background: color-mix(in srgb, var(--el-text-color-secondary) 10%, transparent);
}

.ws-menu .workload-menu .menu-branch > .el-menu > .el-menu-item {
  height: 40px;
  line-height: 40px;
  margin: 4px 10px 4px 44px;
  padding-left: 18px !important;
  border-radius: 8px;
  position: relative;
}

.ws-menu .workload-menu .menu-branch > .el-menu > .el-menu-item.is-active {
  color: var(--safe-primary);
  background: color-mix(in srgb, var(--safe-primary) 14%, transparent);
}

.ws-menu .workload-menu .menu-branch > .el-menu > .el-menu-item.is-active::before {
  content: '';
  position: absolute;
  left: 8px;
  top: 10px;
  bottom: 10px;
  width: 2px;
  border-radius: 999px;
  background: var(--safe-primary);
}
</style>

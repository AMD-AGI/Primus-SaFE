<template>
  <el-sub-menu v-if="visibleChildren.length" :index="item.index" class="menu-branch">
    <template #title>
      <MenuItemIcon
        v-if="item.icon"
        :index="item.index"
        :light="item.icon.light"
        :dark="item.icon.dark"
        :active="item.icon.active"
        :size="16"
        match="prefix"
      />
      <el-icon v-else-if="item.elIcon" class="menu-el-icon">
        <component :is="item.elIcon" />
      </el-icon>
      <span>{{ item.name }}</span>
    </template>
    <MenuItem v-for="child in visibleChildren" :key="child.index" :item="child" />
  </el-sub-menu>

  <el-tooltip v-else-if="showTooltip" :content="item.tooltip" placement="right">
    <el-menu-item :index="item.index" :disabled="true" :data-tour="item.dataTour">
      <MenuItemIcon
        v-if="item.icon"
        :index="item.index"
        :light="item.icon.light"
        :dark="item.icon.dark"
        :active="item.icon.active"
        :size="16"
        match="prefix"
      />
      <el-icon v-else-if="item.elIcon" class="menu-el-icon">
        <component :is="item.elIcon" />
      </el-icon>
      {{ item.name }}
    </el-menu-item>
  </el-tooltip>
  <el-menu-item v-else :index="item.index" :disabled="!enabled" :data-tour="item.dataTour">
    <MenuItemIcon
      v-if="item.icon"
      :index="item.index"
      :light="item.icon.light"
      :dark="item.icon.dark"
      :active="item.icon.active"
      :size="16"
      match="prefix"
    />
    <el-icon v-else-if="item.elIcon" class="menu-el-icon">
      <component :is="item.elIcon" />
    </el-icon>
    {{ item.name }}
    <span v-if="count" class="menu-count">{{ count > 99 ? '99+' : count }}</span>
  </el-menu-item>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import MenuItemIcon from '@/components/Base/MenuItemIcon.vue'
import type { MenuEntry } from './consoleMenu'

const props = defineProps<{
  item: MenuEntry
  // What waits on the entry's page, such as its open faults.
  count?: number
}>()

// Use computed to ensure reactive updates
const enabled = computed(() => props.item.canAccess !== false)
const showTooltip = computed(() => !enabled.value && props.item.tooltip)
const visibleChildren = computed(() => (props.item.children || []).filter((child) => child.canAccess !== false))
</script>
<style scoped>
/* An Element icon takes the box of the image icons beside it, so the names line up. */
.el-menu-item > .menu-el-icon,
.el-sub-menu__title > .menu-el-icon {
  width: 16px;
  margin-right: 8px;
  font-size: 16px;
}

.menu-count {
  margin-left: auto;
  min-width: 20px;
  padding: 0 6px;
  border-radius: 999px;
  background: color-mix(in srgb, var(--el-color-danger) 16%, transparent);
  color: var(--el-color-danger);
  font-size: 11px;
  font-weight: 600;
  line-height: 18px;
  text-align: center;
}
</style>

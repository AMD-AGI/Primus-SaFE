<template>
  <div class="flex h-full flex-col gap-4">
    <div class="flex shrink-0 flex-wrap items-center gap-3">
      <slot name="toolbar">
        <el-button v-if="createLabel" type="primary" round :icon="Plus" @click="emit('create')">
          {{ createLabel }}
        </el-button>
        <div class="ml-auto">
          <el-button :icon="Refresh" @click="emit('refresh')">Refresh</el-button>
        </div>
      </slot>
    </div>
    <slot name="notices" />
    <el-card class="min-h-0 flex-1 safe-card" body-class="flex flex-col gap-4" shadow="never">
      <div class="alert-table min-h-48 flex-1">
        <slot />
      </div>
      <el-pagination
        v-model:current-page="page"
        v-model:page-size="pageSize"
        class="shrink-0 justify-end"
        :page-sizes="[20, 50, 100]"
        :total="total"
        layout="total, sizes, prev, pager, next"
        @current-change="emit('current-change')"
        @size-change="emit('size-change')"
      />
    </el-card>
  </div>
</template>

<script setup lang="ts">
import { Plus, Refresh } from '@element-plus/icons-vue'

defineProps<{ total: number; createLabel?: string }>()
const page = defineModel<number>('page', { required: true })
const pageSize = defineModel<number>('pageSize', { required: true })
const emit = defineEmits<{
  create: []
  refresh: []
  'current-change': []
  'size-change': []
}>()
</script>

<style scoped>
/* Fixed cells must hide the text scrolling behind the theme's translucent rows. */
.alert-table :deep(.el-table__cell.el-table-fixed-column--right) {
  background: var(--safe-card) !important;
}
.dark .alert-table :deep(th.el-table-fixed-column--right),
.dark .alert-table :deep(.el-table__row:hover > td.el-table-fixed-column--right) {
  background: var(--safe-card-2) !important;
}
</style>

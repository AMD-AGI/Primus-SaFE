<template>
  <div class="flex h-full flex-col gap-4">
    <div class="flex shrink-0 flex-wrap items-center gap-3">
      <slot name="toolbar" />
    </div>
    <slot name="notices" />
    <el-card class="min-h-0 flex-1 safe-card" body-class="flex flex-col gap-4" shadow="never">
      <div class="min-h-48 flex-1">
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
defineProps<{ total: number }>()
const page = defineModel<number>('page', { required: true })
const pageSize = defineModel<number>('pageSize', { required: true })
const emit = defineEmits<{ 'current-change': []; 'size-change': [] }>()
</script>

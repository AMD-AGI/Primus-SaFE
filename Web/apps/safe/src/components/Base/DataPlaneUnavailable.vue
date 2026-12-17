<template>
  <el-result icon="warning" :title="text.title" :sub-title="text.detail">
    <template #extra>
      <el-button type="primary" @click="emit('retry')">Retry</el-button>
    </template>
  </el-result>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { describeDataPlaneFailure, type DataPlaneFailure } from '@/utils/httpStatus'

type Props = {
  failure: DataPlaneFailure
}

const props = defineProps<Props>()
const emit = defineEmits<{ retry: [] }>()

const text = computed(() => describeDataPlaneFailure(props.failure))
</script>

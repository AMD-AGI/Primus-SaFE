<template>
  <el-link v-if="to" type="primary" v-route="to" @click.stop>{{ subject.name }}</el-link>
  <span v-else>{{ subject.name }}</span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { AlertSubject } from '@/services/alert/type'
import { nodeRoute, workloadRoute } from '../alertView'

const props = defineProps<{ subject: AlertSubject }>()

/** A cluster has no page, nor has a workload of a kind the console does not know. */
const to = computed(() => {
  const s = props.subject
  if (s.kind === 'node') return nodeRoute(s.name)
  if (s.kind === 'workload') return workloadRoute(s.workloadKind, s.workloadId)
  return undefined
})
</script>

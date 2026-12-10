<template>
  <el-link
    v-if="subject.kind === 'node'"
    type="primary"
    v-route="nodeRoute(subject.name)"
    @click.stop
  >
    {{ subject.name }}
  </el-link>
  <el-link
    v-else-if="subject.kind === 'workload'"
    type="primary"
    :disabled="opening"
    @click.stop="openWorkload"
  >
    {{ subject.name }}
  </el-link>
  <span v-else>{{ subject.name }}</span>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import type { AlertSubject } from '@/services/alert/type'
import { getWorkloadDetail } from '@/services/workload'
import { nodeRoute, workloadRoute } from '../alertView'

const props = defineProps<{ subject: AlertSubject }>()

const router = useRouter()
const opening = ref(false)

const openWorkload = async () => {
  if (props.subject.kind !== 'workload') return
  const id = props.subject.workloadId
  opening.value = true
  try {
    const wl = await getWorkloadDetail(id)
    const to = workloadRoute(wl?.groupVersionKind?.kind ?? wl?.kind, id)
    if (to) router.push(to)
  } finally {
    opening.value = false
  }
}
</script>

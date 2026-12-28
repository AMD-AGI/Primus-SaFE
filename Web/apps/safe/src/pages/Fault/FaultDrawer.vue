<template>
  <el-drawer v-model="visible" :title="title" size="640px" @open="load" @closed="fault = undefined">
    <div v-loading="loading" class="min-h-40">
      <template v-if="fault">
        <el-alert
          v-if="isolation?.needsAdmin"
          class="mb-4"
          type="error"
          show-icon
          :closable="false"
          :title="isolation.text"
          :description="NEEDS_ADMIN_HINT"
        />
        <el-descriptions :column="2" border>
          <el-descriptions-item label="State">
            <el-tag v-if="fault.state" :type="STATE_TAG[fault.state]" size="small">
              {{ fault.state }}
            </el-tag>
            <template v-else>-</template>
          </el-descriptions-item>
          <el-descriptions-item label="Isolated">{{ isolation?.text ?? '-' }}</el-descriptions-item>
          <el-descriptions-item label="Node">{{ fault.nodeId || '-' }}</el-descriptions-item>
          <el-descriptions-item label="Cluster">{{ fault.clusterId || '-' }}</el-descriptions-item>
          <el-descriptions-item label="Source">
            <template v-if="fault.source === 'alert'">Alert rule {{ fault.rule }}</template>
            <template v-else-if="fault.source === 'condition'">Node check</template>
            <template v-else>-</template>
          </el-descriptions-item>
          <el-descriptions-item label="Severity">{{ fault.severity || '-' }}</el-descriptions-item>
          <el-descriptions-item label="Action">{{ fault.action || '-' }}</el-descriptions-item>
          <el-descriptions-item label="Phase">{{ fault.phase || '-' }}</el-descriptions-item>
          <el-descriptions-item label="Created">
            {{ formatTimeStr(fault.creationTime) }}
          </el-descriptions-item>
          <el-descriptions-item label="Ended">{{
            formatTimeStr(fault.deletionTime)
          }}</el-descriptions-item>
          <el-descriptions-item label="ID" :span="2">
            {{ fault.id }}
            <el-icon class="ml-1 cursor-pointer" size="12" @click="copyText(fault.id)">
              <CopyDocument />
            </el-icon>
          </el-descriptions-item>
          <el-descriptions-item label="Message" :span="2">
            <div class="whitespace-pre-wrap break-words">{{ fault.message || '-' }}</div>
          </el-descriptions-item>
        </el-descriptions>

        <el-text v-for="note in notes" :key="note" tag="p" class="mt-3" type="info" size="small">
          {{ note }}
        </el-text>

        <template v-if="fault.alerts?.length">
          <div class="mt-6 mb-2 font-500">{{ alertsTitle }}</div>
          <el-table :data="fault.alerts" size="small" border>
            <el-table-column label="Alert" min-width="200">
              <template #default="{ row }">
                <el-link type="primary" @click="openAlert(row.alertId)">{{ row.alertId }}</el-link>
              </template>
            </el-table-column>
            <el-table-column label="Fired" min-width="160">
              <template #default="{ row }">{{ formatTimeStr(row.startsAt) }}</template>
            </el-table-column>
            <el-table-column label="Resolved" min-width="160">
              <template #default="{ row }">
                <template v-if="row.endsAt">{{ formatTimeStr(row.endsAt) }}</template>
                <el-tag v-else type="danger" size="small">firing</el-tag>
              </template>
            </el-table-column>
          </el-table>
        </template>
      </template>
    </div>
    <template #footer>
      <el-button @click="visible = false">Close</el-button>
      <el-button v-if="fault && canStop(fault)" type="warning" @click="emit('stop', fault.id)">
        Stop
      </el-button>
    </template>
  </el-drawer>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { CopyDocument } from '@element-plus/icons-vue'
import { getFault, type FaultDetail } from '@/services'
import { copyText, formatTimeStr } from '@/utils'
import { NEEDS_ADMIN_HINT, STATE_TAG, canStop, isolationOf } from './faultView'

const visible = defineModel<boolean>({ required: true })
const props = defineProps<{ faultId: string }>()
const emit = defineEmits<{ stop: [id: string] }>()

const router = useRouter()
const fault = ref<FaultDetail>()
const loading = ref(false)

const title = computed(() => (fault.value ? `Fault on ${fault.value.nodeId || '-'}` : 'Fault'))
const isolation = computed(() => fault.value && isolationOf(fault.value))

const alertsTitle = computed(() => {
  const shown = fault.value?.alerts.length ?? 0
  const total = fault.value?.alertCount ?? shown
  return total > shown ? `Alerts (${shown} of ${total} shown)` : `Alerts (${shown})`
})

const notes = computed(() => {
  const f = fault.value
  if (!f) return []
  const out: string[] = []
  if (f.source === 'alert' && f.autoRepair === false) {
    out.push('The isolation stays after the alerts resolve, until a person stops this fault.')
  }
  if (f.recoveringSince) {
    const resolved = `All alerts resolved at ${formatTimeStr(f.recoveringSince)}`
    out.push(
      f.autoRepair === false
        ? `${resolved}.`
        : `${resolved}; the fault ends 5 minutes later if none fires again.`,
    )
  }
  if (f.stoppedBy) out.push(`Stopped by ${f.stoppedBy} at ${formatTimeStr(f.stoppedTime)}.`)
  return out
})

const load = async () => {
  loading.value = true
  try {
    fault.value = await getFault(props.faultId)
  } finally {
    loading.value = false
  }
}

const openAlert = (id: string) => router.push(`/alerts/${encodeURIComponent(id)}`)

defineExpose({ load })
</script>

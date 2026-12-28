<template>
  <div v-loading="loading">
    <div class="flex items-center justify-between mb-4">
      <el-breadcrumb separator="/">
        <el-breadcrumb-item :to="{ path: '/alerts' }">Alerts</el-breadcrumb-item>
        <el-breadcrumb-item>{{ alert?.name ?? id }}</el-breadcrumb-item>
      </el-breadcrumb>
      <div class="flex items-center gap-2">
        <el-button
          v-if="alert && userStore.isManager"
          :icon="MuteNotification"
          @click="silenceVisible = true"
        >
          Silence
        </el-button>
        <el-button :icon="Refresh" @click="load">Refresh</el-button>
      </div>
    </div>

    <el-result
      v-if="notFound"
      icon="info"
      title="Alert not found"
      :sub-title="`It did not fire in the ${windowText}, or it is not visible to you.`"
    />
    <DataPlaneUnavailable v-else-if="failure" :failure="failure" @retry="load" />
    <template v-else-if="alert">
      <el-card class="safe-card" shadow="never">
        <div class="flex flex-wrap items-center gap-3">
          <h2 class="text-xl font-semibold">{{ alert.name }}</h2>
          <el-tag :type="SEVERITY_TAG[alert.severity as AlertSeverity] ?? 'info'">
            {{ alert.severity }}
          </el-tag>
          <el-tag :type="STATE_TAG[alert.state]" effect="plain">{{ alert.state }}</el-tag>
          <el-tag v-if="alert.silenced" type="info" effect="plain">silenced</el-tag>
        </div>
        <div v-if="alert.summary" class="mt-2 text-[var(--el-text-color-secondary)]">
          {{ alert.summary }}
        </div>
        <el-descriptions class="mt-4" :column="3" border>
          <el-descriptions-item label="Subject">
            <AlertSubjectLink :subject="alert.subject" />
            <span class="ml-1 text-[var(--el-text-color-secondary)]"
              >({{ alert.subject.kind }})</span
            >
          </el-descriptions-item>
          <el-descriptions-item label="Cluster">{{ alert.cluster }}</el-descriptions-item>
          <el-descriptions-item label="Rule">
            <el-link
              type="primary"
              v-route="{ path: '/alerts', query: { rule: alert.rule, window: countWindow } }"
            >
              {{ alert.rule }}
            </el-link>
          </el-descriptions-item>
          <el-descriptions-item v-if="alert.fault" label="Fault">
            <el-tag :type="FAULT_STATE_TAG[alert.fault.state]" size="small">
              {{ alert.fault.state }}
            </el-tag>
            <el-link class="ml-2" type="primary" v-route="faultRoute(alert.fault.id)">Open</el-link>
          </el-descriptions-item>
          <el-descriptions-item label="Started">{{
            formatTimeStr(alert.startsAt)
          }}</el-descriptions-item>
          <el-descriptions-item :label="alert.endsAt ? 'Ended' : 'Last Seen'">
            {{ formatTimeStr(alert.endsAt ?? alert.lastSeenAt) }}
          </el-descriptions-item>
          <el-descriptions-item :label="`Count, ${windowText}`">{{
            alert.count
          }}</el-descriptions-item>
          <el-descriptions-item v-if="alert.subject.workspace" label="Workspace">
            {{ alert.subject.workspace }}
          </el-descriptions-item>
          <el-descriptions-item v-if="alert.silences.length" label="Silenced By" :span="3">
            <el-link
              v-for="s in alert.silences"
              :key="s"
              class="mr-3"
              type="primary"
              v-route="{ path: '/alerts', query: { silence: s, window: countWindow } }"
            >
              {{ s }}
            </el-link>
          </el-descriptions-item>
        </el-descriptions>
      </el-card>

      <el-card class="safe-card mt-4" shadow="never">
        <template #header>Labels</template>
        <div class="flex flex-wrap gap-2">
          <el-tag v-for="(v, k) in alert.labels" :key="k" type="info" effect="plain">
            {{ k }}={{ v }}
          </el-tag>
        </div>
      </el-card>

      <el-card v-if="Object.keys(alert.annotations).length" class="safe-card mt-4" shadow="never">
        <template #header>Annotations</template>
        <el-descriptions :column="1" border>
          <el-descriptions-item v-for="(v, k) in alert.annotations" :key="k" :label="String(k)">
            {{ v }}
          </el-descriptions-item>
        </el-descriptions>
      </el-card>

      <el-card class="safe-card mt-4" shadow="never">
        <template #header>State Changes</template>
        <el-timeline v-if="alert.events.length">
          <el-timeline-item
            v-for="(e, i) in alert.events"
            :key="i"
            :timestamp="formatTimeStr(e.time)"
            :type="STATE_TAG[e.state]"
          >
            {{ e.state }}
          </el-timeline-item>
        </el-timeline>
        <el-empty v-else :image-size="60" description="No state changes" />
      </el-card>

      <!-- The apiserver returns an alert's deliveries to administrators only. -->
      <el-card v-if="userStore.hasManagerAccess" class="safe-card mt-4" shadow="never">
        <template #header>Notifications</template>
        <DeliveryTable :rows="alert.deliveries" />
      </el-card>
    </template>

    <SilenceDialog v-model="silenceVisible" :from="silenceFrom" @created="load" />
  </div>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { MuteNotification, Refresh } from '@element-plus/icons-vue'
import DataPlaneUnavailable from '@/components/Base/DataPlaneUnavailable.vue'
import { STATE_TAG as FAULT_STATE_TAG, faultRoute } from '@/pages/Fault/faultView'
import { getAlert } from '@/services/alert'
import type { AlertDetail, AlertSeverity } from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { formatTimeStr } from '@/utils'
import { dataPlaneFailureOf, statusOf, type DataPlaneFailure } from '@/utils/httpStatus'
import AlertSubjectLink from './Components/AlertSubjectLink.vue'
import DeliveryTable from './Components/DeliveryTable.vue'
import SilenceDialog from './Components/SilenceDialog.vue'
import {
  SEVERITY_TAG,
  STATE_TAG,
  WINDOW_LABEL,
  silenceMatchersOf,
  windowOf,
  windowRange,
} from './alertView'

const props = defineProps<{ id: string }>()
const userStore = useUserStore()

// The list's window when opened from it; a link from elsewhere carries none and gets the interface's 30 days.
const countWindow = windowOf(useRoute().query, '30d')
const windowText = WINDOW_LABEL[countWindow].toLowerCase()

const alert = ref<AlertDetail | null>(null)
const failure = ref<DataPlaneFailure>()
const notFound = ref(false)
const loading = ref(false)

const silenceVisible = ref(false)
// Removing matchers in the dialog widens the silence beyond this alert.
const silenceFrom = computed(() => ({
  matchers: alert.value ? silenceMatchersOf(alert.value) : [],
  comment: '',
}))

let seq = 0
async function load() {
  const mySeq = ++seq
  loading.value = true
  failure.value = undefined
  notFound.value = false
  try {
    const res = await getAlert(props.id, windowRange(countWindow))
    if (mySeq === seq) alert.value = res
  } catch (e) {
    if (mySeq !== seq) return
    failure.value = dataPlaneFailureOf(e)
    notFound.value = statusOf(e) === 404
  } finally {
    if (mySeq === seq) loading.value = false
  }
}

watch(() => props.id, load, { immediate: true })

defineOptions({
  name: 'AlertDetailPage',
})
</script>

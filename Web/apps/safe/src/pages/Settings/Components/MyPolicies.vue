<template>
  <el-card class="safe-card" shadow="never">
    <template #header>
      <span class="card-title">My policies</span>
    </template>
    <div v-if="!workspaces.length" class="text-[13px] text-gray-400">You have no workspaces.</div>
    <template v-else>
      <div class="flex flex-wrap items-center gap-2 mb-3">
        <el-select v-model="workspace" style="width: 220px" placeholder="Workspace">
          <el-option v-for="w in workspaces" :key="w.id" :label="w.name || w.id" :value="w.id" />
        </el-select>
        <el-select v-model="kind" style="width: 200px" filterable>
          <el-option-group v-for="s in SCOPES" :key="s" :label="s">
            <el-option v-for="k in SCOPE_KINDS[s]" :key="k" :label="k" :value="k" />
          </el-option-group>
        </el-select>
      </div>
      <el-alert
        v-if="loadError"
        :title="loadError"
        type="error"
        show-icon
        :closable="false"
        class="mb-3"
      />
      <el-descriptions v-if="data" v-loading="loading" :column="1" border size="small">
        <el-descriptions-item label="Teams">{{
          data.teams.join(', ') || '—'
        }}</el-descriptions-item>
        <el-descriptions-item
          v-for="d in RESOURCE_DIMS"
          :key="d"
          :label="`${DIM_LABELS[d]} (all your workloads)`"
        >
          {{ formatCap(data.maxResources[d]) }}
          <span class="src">{{ resourceSource(d) }}</span>
        </el-descriptions-item>
        <el-descriptions-item
          v-for="t in data.teamTotals ?? []"
          :key="t.team"
          :label="`Team total ${t.team}`"
        >
          GPU {{ formatCap(t.gpu) }} · CPU {{ formatCap(t.cpu) }} · Memory {{ formatCap(t.memory) }}
        </el-descriptions-item>
        <el-descriptions-item label="Max runtime">
          {{ runtimeText }}
          <span class="src">{{ data.maxRuntime.policy }}</span>
        </el-descriptions-item>
        <el-descriptions-item label="Idle timeout">
          {{
            !data.idleTime.value ? '—' : data.idleTime.value === '-1' ? 'none' : data.idleTime.value
          }}
          <span class="src">{{ data.idleTime.policy }}</span>
        </el-descriptions-item>
        <el-descriptions-item label="Low utilization reclaim">
          <template v-if="data.lowUtilization.exempt"
            >exempt ({{ data.lowUtilization.exempt.reason }})</template
          >
          <template v-else-if="!data.lowUtilization.allOf.length">not checked</template>
          <template v-else>
            checked
            <span class="src">{{ data.lowUtilization.allOf.map((v) => v.policy).join(', ') }}</span>
          </template>
        </el-descriptions-item>
        <el-descriptions-item v-if="data.workloadMaxNodes" label="Nodes per workload">
          {{ data.workloadMaxNodes.nodes }}
          <span class="src">{{ data.workloadMaxNodes.policy }}</span>
        </el-descriptions-item>
        <el-descriptions-item label="Matched policies">
          <div
            v-for="m in data.matched"
            :key="`${m.set}-${m.level}-${m.policy}`"
            class="text-[12px]"
          >
            <code>{{ m.policy }}</code> · {{ m.set }} · {{ m.level }}
          </div>
          <span v-if="!data.matched.length">—</span>
        </el-descriptions-item>
      </el-descriptions>
    </template>
  </el-card>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue'
import axios from 'axios'
import { getEffectivePolicy, type EffectivePolicyResp } from '@/services'
import { useUserStore } from '@/stores/user'
import { useWorkspaceStore } from '@/stores/workspace'
import {
  DIM_LABELS,
  RESOURCE_DIMS,
  SCOPES,
  SCOPE_KINDS,
  formatCap,
  formatSeconds,
  type ResourceDim,
} from '@/pages/Workspace/Components/policyFormat'

const userStore = useUserStore()
const wsStore = useWorkspaceStore()
// System administrators have no workspace list of their own, so they pick from every workspace.
const workspaces = computed(() => {
  const own = userStore.profile?.workspaces ?? []
  if (own.length || !userStore.hasManagerAccess) return own
  return wsStore.items.map((w) => ({ id: w.workspaceId, name: w.workspaceName }))
})
const workspace = ref('')
const kind = ref('PyTorchJob')
const data = ref<EffectivePolicyResp>()
const loading = ref(false)
const loadError = ref('')

const errorText = (err: unknown) => {
  const body = axios.isAxiosError(err) ? err.response?.data : undefined
  const message = body?.errorMessage || body?.message
  return `Could not read your policies${message ? `: ${message}` : '.'}`
}

const resourceSource = (d: ResourceDim) => {
  if (!data.value) return ''
  const key = `${d}Policy` as const
  return data.value.maxResources[key] ?? ''
}

// A policy that lifts the ceiling comes back as zero seconds with that policy's name.
const runtimeText = computed(() => {
  const r = data.value?.maxRuntime
  if (r && !r.seconds && r.policy) return 'no limit'
  return formatSeconds(r?.seconds)
})

watch(
  workspaces,
  (list) => {
    if (workspace.value || !list.length) return
    const current = list.find((w) => w.id === wsStore.currentWorkspaceId)
    workspace.value = (current ?? list[0]).id
  },
  { immediate: true },
)

// Only the response to the latest selection is shown; an earlier one that arrives later is dropped.
let requestSeq = 0
watch(
  [workspace, kind],
  async ([ws, k]) => {
    if (!ws) return
    const seq = ++requestSeq
    loading.value = true
    loadError.value = ''
    try {
      // Settings opens this card for every visit, so a failure is shown here rather than as a toast.
      const res = await getEffectivePolicy(ws, k, undefined, true)
      if (seq === requestSeq) data.value = res
    } catch (err) {
      if (seq === requestSeq) {
        data.value = undefined
        loadError.value = errorText(err)
      }
      console.error(err)
    } finally {
      if (seq === requestSeq) loading.value = false
    }
  },
  { immediate: true },
)
</script>

<style scoped>
.card-title {
  font-weight: 600;
}
.src {
  margin-left: 8px;
  font-size: 12px;
  color: var(--el-text-color-secondary);
}
</style>

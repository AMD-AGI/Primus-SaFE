<template>
  <div>
    <div class="flex flex-wrap items-center gap-2 mb-3">
      <el-input
        v-if="!workspaceId"
        v-model="filters.workspace"
        placeholder="Workspace"
        clearable
        style="width: 180px"
      />
      <el-input
        v-model="filters.subject"
        placeholder="Member (user ID)"
        clearable
        style="width: 200px"
      />
      <el-input v-model="filters.team" placeholder="Team" clearable style="width: 150px" />
      <el-input
        v-model="filters.actor"
        placeholder="Changed by (user ID)"
        clearable
        style="width: 200px"
      />
      <el-select
        v-model="filters.actions"
        multiple
        collapse-tags
        clearable
        placeholder="Action"
        style="width: 220px"
      >
        <el-option v-for="a in AUDIT_ACTIONS" :key="a" :label="a" :value="a" />
      </el-select>
      <el-date-picker
        v-model="filters.range"
        type="datetimerange"
        start-placeholder="Since"
        end-placeholder="Until"
        style="width: 360px"
      />
      <el-button type="primary" @click="onSearch">Search</el-button>
    </div>

    <el-table
      :data="items"
      size="default"
      v-loading="loading"
      :element-loading-text="$loadingText"
      empty-text="No changes"
      @row-click="openDetail"
      row-class-name="cursor-pointer"
    >
      <el-table-column label="Time" width="180">
        <template #default="{ row }">{{
          dayjs(row.createTime).format('YYYY-MM-DD HH:mm:ss')
        }}</template>
      </el-table-column>
      <el-table-column label="Changed by" min-width="170">
        <template #default="{ row }">
          <div class="flex flex-col">
            <span>{{ row.actorName || row.actorId }}</span>
            <span class="text-[12px] text-gray-400">{{ row.actorRole }} · {{ row.source }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column prop="action" label="Action" min-width="170" />
      <el-table-column v-if="!workspaceId" prop="workspace" label="Workspace" min-width="150" />
      <el-table-column label="Subject" min-width="180">
        <template #default="{ row }">
          {{
            [row.team && `team ${row.team}`, ...row.subjectUsers].filter(Boolean).join(', ') ||
            row.resourceName
          }}
        </template>
      </el-table-column>
      <el-table-column prop="summary" label="Summary" min-width="220" show-overflow-tooltip />
    </el-table>
    <el-pagination
      class="mt-2"
      :current-page="page"
      :page-size="pageSize"
      :total="total"
      layout="total, sizes, prev, pager, next"
      :page-sizes="[20, 50, 100]"
      @current-change="(p: number) => ((page = p), load())"
      @size-change="(s: number) => ((pageSize = s), (page = 1), load())"
    />

    <el-dialog
      v-model="detailVisible"
      :title="detail ? `${detail.action} · ${detail.resourceName}` : ''"
      width="900px"
      append-to-body
    >
      <template v-if="detail">
        <div class="text-[13px] mb-3">
          {{ dayjs(detail.createTime).format('YYYY-MM-DD HH:mm:ss') }} ·
          {{ detail.actorName || detail.actorId }} ({{ detail.actorRole }}) · {{ detail.source }}
          <span v-if="detail.traceId" class="text-gray-400"> · trace {{ detail.traceId }}</span>
        </div>
        <div class="grid grid-cols-2 gap-3">
          <div>
            <div class="font-600 mb-1">Before</div>
            <pre class="json">{{ pretty(detail.before) }}</pre>
          </div>
          <div>
            <div class="font-600 mb-1">After</div>
            <pre class="json">{{ pretty(detail.after) }}</pre>
          </div>
        </div>
      </template>
    </el-dialog>
  </div>
</template>

<script lang="ts" setup>
import { onMounted, reactive, ref, watch } from 'vue'
import dayjs from 'dayjs'
import { getPolicyAudit, listPolicyAudits, type PolicyAuditItem } from '@/services'
import { AUDIT_ACTIONS } from './policyFormat'

const props = defineProps<{
  // Set to show the changes of one workspace only
  workspaceId?: string
  // The member to filter by; each new seq resets the filters to that member
  subject?: { user: string; seq: number }
}>()

const emptyFilters = () => ({
  workspace: '',
  subject: props.subject?.user ?? '',
  team: '',
  actor: '',
  actions: [] as string[],
  range: null as [Date, Date] | null,
})
const filters = reactive(emptyFilters())
const items = ref<PolicyAuditItem[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = ref(20)
const loading = ref(false)

// Only the response to the latest filters and page is shown; an earlier one that arrives later is
// dropped.
let requestSeq = 0
const load = async () => {
  const seq = ++requestSeq
  loading.value = true
  try {
    const res = await listPolicyAudits({
      workspace: props.workspaceId || filters.workspace.trim() || undefined,
      subject: filters.subject.trim() || undefined,
      team: filters.team.trim() || undefined,
      actor: filters.actor.trim() || undefined,
      action: filters.actions.length ? filters.actions.join(',') : undefined,
      since: filters.range?.[0]?.toISOString(),
      until: filters.range?.[1]?.toISOString(),
      offset: (page.value - 1) * pageSize.value,
      limit: pageSize.value,
    })
    if (seq !== requestSeq) return
    items.value = res?.items ?? []
    total.value = res?.totalCount ?? 0
  } finally {
    if (seq === requestSeq) loading.value = false
  }
}

const onSearch = () => {
  page.value = 1
  void load()
}

watch(
  () => props.subject?.seq,
  () => {
    Object.assign(filters, emptyFilters())
    onSearch()
  },
)

const detailVisible = ref(false)
const detail = ref<PolicyAuditItem>()
const openDetail = async (row: PolicyAuditItem) => {
  try {
    detail.value = await getPolicyAudit(row.id)
    detailVisible.value = true
  } catch (err) {
    console.error(err)
  }
}

const pretty = (v: unknown) => (v === undefined || v === null ? '—' : JSON.stringify(v, null, 2))

onMounted(load)
</script>

<style scoped>
.json {
  margin: 0;
  padding: 8px;
  max-height: 420px;
  overflow: auto;
  font-size: 12px;
  background: var(--el-fill-color-light);
  border-radius: 6px;
}
</style>

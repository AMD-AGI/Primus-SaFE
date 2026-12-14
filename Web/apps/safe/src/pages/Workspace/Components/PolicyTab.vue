<template>
  <div v-loading="loading" :element-loading-text="$loadingText">
    <el-alert
      v-if="state"
      class="mb-3"
      :type="state.quotaFromPolicies ? 'success' : 'info'"
      :closable="false"
      show-icon
      :title="
        state.quotaFromPolicies
          ? 'All limits come from policies. The Qos is kept but no longer read.'
          : 'Resource and runtime limits are still read from Qos until the migration finishes. Changes are saved to policies and take effect once limits are read from policies.'
      "
    />

    <h4 class="section-title">Workspace</h4>
    <div class="flex items-center gap-3 mb-1">
      <span class="text-[13px] text-gray-500 w-[120px]">Default tier</span>
      <el-select
        v-if="isAdmin"
        :model-value="state?.defaultTier ?? ''"
        style="width: 260px"
        :loading="tierSaving"
        @change="(v: string) => saveTiers({ default: v })"
      >
        <el-option label="None" value="" />
        <el-option v-for="t in tiers" :key="t.name" :label="t.label" :value="t.name" />
      </el-select>
      <el-tag v-else type="info">{{ state?.defaultTier || 'None' }}</el-tag>
      <span v-if="defaultTierOption" class="text-[12px] text-gray-400">
        {{ tierSummary(defaultTierOption) }}
      </span>
    </div>
    <div class="text-[12px] text-gray-400 mb-3">
      Applies to every member without a team tier or a tier of their own.
      <template v-if="!isAdmin"
        >Only system administrators change the default and team tiers.</template
      >
    </div>

    <h4 class="section-title">Teams</h4>
    <el-table :data="teamRows" size="default" empty-text="No bound teams">
      <el-table-column label="Team" prop="team" min-width="180" />
      <el-table-column label="Tier" min-width="240">
        <template #default="{ row }">
          <el-select
            v-if="isAdmin"
            :model-value="row.tier ?? ''"
            style="width: 220px"
            :loading="tierSaving"
            @change="(v: string) => saveTiers({ teams: { [row.team]: v } })"
          >
            <el-option label="Inherit the default" value="" />
            <el-option v-for="t in tiers" :key="t.name" :label="t.label" :value="t.name" />
          </el-select>
          <span v-else>{{ row.tier || 'Inherit the default' }}</span>
        </template>
      </el-table-column>
      <el-table-column label="Team total" min-width="220">
        <template #default="{ row }">
          <span v-if="row.total">
            GPU {{ formatCap(row.total.gpu) }} · CPU {{ formatCap(row.total.cpu) }} · Memory
            {{ formatCap(row.total.memory) }}
          </span>
          <span v-else>—</span>
        </template>
      </el-table-column>
    </el-table>

    <div class="flex flex-wrap items-center justify-between gap-2 mt-5 mb-2">
      <h4 class="section-title m-0">Members</h4>
      <div class="flex items-center gap-2">
        <el-input v-model="search" placeholder="Search name or ID" clearable style="width: 220px" />
        <el-button :disabled="!selected.length || !canEdit" @click="openBatch">
          Set tier for {{ selected.length || '' }} selected
        </el-button>
      </div>
    </div>
    <el-table
      :data="pageRows"
      size="default"
      row-key="user"
      empty-text="No members"
      @selection-change="(rows: MemberRow[]) => (selected = rows)"
    >
      <el-table-column v-if="canEdit" type="selection" width="48" :selectable="editable" />
      <el-table-column label="Member" min-width="200">
        <template #default="{ row }">
          <div class="flex flex-col">
            <span>
              {{ row.name || row.user }}
              <el-tag v-if="row.user === userStore.userId" size="small" class="ml-1">you</el-tag>
            </span>
            <span class="text-[12px] text-gray-400">{{ row.user }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Teams" min-width="120">
        <template #default="{ row }">{{ row.policy?.teams?.join(', ') || '—' }}</template>
      </el-table-column>
      <el-table-column label="Tier" min-width="170">
        <template #default="{ row }">
          <template v-if="row.policy">
            <el-tag v-if="row.policy.tier" type="primary">{{ row.policy.tier }}</el-tag>
            <span v-else class="text-gray-500"
              >{{ row.policy.inheritedTier || 'none' }} (inherited)</span
            >
          </template>
          <span v-else>…</span>
        </template>
      </el-table-column>
      <el-table-column v-for="d in RESOURCE_DIMS" :key="d" :label="DIM_LABELS[d]" width="110">
        <template #default="{ row }">
          <template v-if="row.policy">
            <el-tooltip :content="sourcePolicy(row.policy, d)" placement="top">
              <span :class="{ custom: isOwnDimension(row.policy.personal, d) }">
                {{ formatCap(row.policy.maxResources[d]) }}
              </span>
            </el-tooltip>
          </template>
        </template>
      </el-table-column>
      <el-table-column label="Custom" min-width="160">
        <template #default="{ row }">
          <span class="text-[12px]">{{ personalSummary(row.policy) }}</span>
        </template>
      </el-table-column>
      <el-table-column label="Privileges" min-width="180">
        <template #default="{ row }">
          <el-tag
            v-for="p in row.policy?.privileges ?? []"
            :key="p"
            size="small"
            type="warning"
            class="mr-1"
          >
            {{ privilegeLabel(p) }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Actions" width="150" fixed="right">
        <template #default="{ row }">
          <el-tooltip
            :disabled="editable(row)"
            :content="
              row.user === userStore.userId
                ? 'Workspace managers cannot change their own policies'
                : 'Read only'
            "
            placement="top"
          >
            <span>
              <el-button
                link
                type="primary"
                :disabled="!editable(row) || !row.policy"
                @click="openDrawer(row)"
              >
                Edit
              </el-button>
            </span>
          </el-tooltip>
          <el-button link type="primary" @click="emit('history', row.user)">History</el-button>
        </template>
      </el-table-column>
    </el-table>
    <el-pagination
      class="mt-2"
      :current-page="page"
      :page-size="pageSize"
      :total="filteredRows.length"
      layout="total, prev, pager, next"
      @current-change="onPageChange"
    />

    <MemberPolicyDrawer
      v-model:visible="drawerVisible"
      :workspace-id="workspaceId"
      :member="drawerMember"
      :resource-version="drawerVersion"
      :default-tier="state?.defaultTier"
      :quota-from-policies="!!state?.quotaFromPolicies"
      :tiers="tiers"
      :privilege-policies="privilegePolicies"
      :is-admin="isAdmin"
      @saved="reload"
      @conflict="onConflict"
    />

    <el-dialog v-model="batchVisible" title="Set tier" width="440px">
      <div class="mb-2 text-[13px]">
        {{ selected.length }} members selected on this page. Members selected on other pages are not
        included.
      </div>
      <el-select v-model="batchTier" placeholder="Choose a tier" style="width: 100%">
        <el-option label="Inherit (team or default tier)" value="" />
        <el-option v-for="t in tiers" :key="t.name" :label="t.label" :value="t.name" />
      </el-select>
      <div class="text-[12px] text-gray-400 mt-2">Personal values and privileges are kept.</div>
      <template #footer>
        <el-button @click="batchVisible = false">Cancel</el-button>
        <el-button
          type="primary"
          :loading="batchSaving"
          :disabled="batchTier === undefined"
          @click="onBatch"
          >Apply</el-button
        >
      </template>
    </el-dialog>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import {
  batchMemberPolicies,
  getMemberPolicies,
  getTeamMembers,
  getWorkspaceMembers,
  listPolicies,
  putWorkspaceTiers,
  type MemberPoliciesResp,
  type MemberPolicy,
  type PolicyItem,
  type PutWorkspaceTiersReq,
} from '@/services'
import { useUserStore } from '@/stores/user'
import MemberPolicyDrawer from './MemberPolicyDrawer.vue'
import {
  DIM_LABELS,
  RESOURCE_DIMS,
  formatCap,
  formatSeconds,
  groupTiers,
  isOwnDimension,
  tierSummary,
  type ResourceDim,
  type TierOption,
} from './policyFormat'

interface MemberRow {
  user: string
  name: string
  policy?: MemberPolicy
  // The config version the policy was read at; a save sends it, so a policy cached before another
  // change is refused with 409 rather than written over it
  version?: string
}

const props = defineProps<{ workspaceId: string }>()
const emit = defineEmits<{ (e: 'history', user: string): void }>()

const userStore = useUserStore()
const isAdmin = computed(() => userStore.isManager)
const canEdit = computed(
  () =>
    isAdmin.value ||
    (userStore.profile?.managedWorkspaces ?? []).some((ws) => ws.id === props.workspaceId),
)
// A workspace manager edits every other member; a system administrator edits everyone.
const editable = (row: MemberRow) =>
  canEdit.value && (isAdmin.value || row.user !== userStore.userId)

const loading = ref(false)
const state = ref<MemberPoliciesResp>()
const tiers = ref<TierOption[]>([])
const privilegePolicies = ref<PolicyItem[]>([])
const rows = ref<MemberRow[]>([])
const search = ref('')
const page = ref(1)
const pageSize = 20
const selected = ref<MemberRow[]>([])

const teamRows = computed(() => {
  const bound = new Map((state.value?.teams ?? []).map((t) => [t.team, t]))
  for (const t of memberTeams.value) if (!bound.has(t)) bound.set(t, { team: t })
  return [...bound.values()].sort((a, b) => a.team.localeCompare(b.team))
})
const memberTeams = ref<string[]>([])

const defaultTierOption = computed(() =>
  tiers.value.find((t) => t.name === state.value?.defaultTier),
)

const filteredRows = computed(() => {
  const q = search.value.trim().toLowerCase()
  if (!q) return rows.value
  return rows.value.filter(
    (r) => r.user.toLowerCase().includes(q) || r.name.toLowerCase().includes(q),
  )
})
const pageRows = computed(() =>
  filteredRows.value.slice((page.value - 1) * pageSize, page.value * pageSize),
)

const privilegeLabel = (name: string) =>
  privilegePolicies.value.find((p) => p.name === name)?.privilege?.name || name

// Names where a member's ceiling of a dimension comes from.
const sourcePolicy = (m: MemberPolicy, d: ResourceDim) => {
  if (m.maxResources.source === 'qos') return 'from Qos'
  const key = `${d}Policy` as const
  return m.maxResources[key] || 'no ceiling'
}

const personalSummary = (m?: MemberPolicy) => {
  const p = m?.personal
  if (!p) return ''
  const parts: string[] = []
  for (const d of RESOURCE_DIMS)
    if (p.maxResources?.[d]) parts.push(`${DIM_LABELS[d]} ${formatCap(p.maxResources[d])}`)
  for (const [s, v] of Object.entries(p.maxRuntime ?? {})) parts.push(`${s} ${formatSeconds(v)}`)
  for (const [s, v] of Object.entries(p.idleTime ?? {}))
    parts.push(`idle ${s} ${v === '-1' ? 'none' : v}`)
  return parts.join(' · ')
}

// Collects the members of the workspace: users granted directly, members of bound teams that
// signed in to SaFE, and users the config binds something for.
const loadMemberIds = async (bound: MemberPolicy[]) => {
  const names = new Map<string, string>()
  const members = await getWorkspaceMembers(props.workspaceId)
  for (const u of members?.users ?? [])
    names.set(u.id, u.name || u.preferredName || u.email || u.id)
  memberTeams.value = (members?.teams ?? []).map((t) => t.id)
  const teamLists = await Promise.all(
    memberTeams.value.map((t) => getTeamMembers(t).catch(() => undefined)),
  )
  for (const list of teamLists)
    for (const m of list?.items ?? [])
      if (m.registered !== false && !names.has(m.userId))
        names.set(m.userId, m.name || m.preferredName || m.email || m.userId)
  for (const b of bound) if (!names.has(b.user)) names.set(b.user, b.userName || b.user)
  return [...names.entries()]
    .map(([user, name]) => ({ user, name }))
    .sort((a, b) => a.name.localeCompare(b.name))
}

// Only the latest read applies: an earlier one that arrives later would put older values and an
// older version back. A reload starts a new read of its own, so it drops every read before it.
let reloadSeq = 0
let pageSeq = 0

// Reads the policies of the members on the current page.
const loadPage = async () => {
  const seq = ++pageSeq
  const target = rows.value
  const missing = pageRows.value.filter((r) => !r.policy).map((r) => r.user)
  if (!missing.length) return
  const res = await getMemberPolicies(props.workspaceId, missing)
  if (seq !== pageSeq) return
  state.value = { ...res, items: [] }
  const byUser = new Map(res.items.map((m) => [m.user, m]))
  for (const r of target) {
    const m = byUser.get(r.user)
    if (m) {
      r.policy = m
      r.version = res.resourceVersion
    }
  }
}

const reload = async () => {
  const seq = ++reloadSeq
  ++pageSeq
  loading.value = true
  try {
    const [res, tierList, privilegeList] = await Promise.all([
      getMemberPolicies(props.workspaceId),
      listPolicies({ type: 'tier' }),
      listPolicies(
        isAdmin.value || userStore.isReadonlyManager
          ? { type: 'privilege' }
          : { type: 'privilege', grantable: true },
      ),
    ])
    if (seq !== reloadSeq) return
    state.value = { ...res, items: [] }
    tiers.value = groupTiers(tierList?.items ?? [], {
      name: res.workspace || props.workspaceId,
      cluster: res.cluster ?? '',
    })
    privilegePolicies.value = privilegeList?.items ?? []
    const members = await loadMemberIds(res.items)
    if (seq !== reloadSeq) return
    rows.value = members.map((r) => {
      const policy = res.items.find((m) => m.user === r.user)
      return { ...r, policy, version: policy ? res.resourceVersion : undefined }
    })
    await loadPage()
  } catch (err) {
    console.error(err)
  } finally {
    if (seq === reloadSeq) loading.value = false
  }
}

const onPageChange = (p: number) => {
  page.value = p
}
watch([page, search], () => {
  if (search.value && page.value > 1 && (page.value - 1) * pageSize >= filteredRows.value.length)
    page.value = 1
  loadPage().catch((err) => console.error(err))
})

const tierSaving = ref(false)
const saveTiers = async (change: Omit<PutWorkspaceTiersReq, 'resourceVersion'>) => {
  tierSaving.value = true
  try {
    await putWorkspaceTiers(props.workspaceId, {
      ...change,
      resourceVersion: state.value?.resourceVersion,
    })
    ElMessage.success('Tier updated.')
  } catch (err) {
    console.error(err)
  } finally {
    tierSaving.value = false
    await reload()
  }
}

const drawerVisible = ref(false)
const drawerMember = ref<MemberPolicy | null>(null)
const drawerVersion = ref<string>()
const openDrawer = (row: MemberRow) => {
  drawerMember.value = row.policy ?? null
  drawerVersion.value = row.version
  drawerVisible.value = true
}
// After a conflict the drawer gets the member read again, so it shows the other change.
const onConflict = async (user: string) => {
  await reload()
  const row = rows.value.find((r) => r.user === user)
  let m = row?.policy
  let version = row?.version
  if (!m) {
    try {
      const res = await getMemberPolicies(props.workspaceId, [user])
      m = res.items.find((i) => i.user === user)
      version = res.resourceVersion
    } catch (err) {
      console.error(err)
      return
    }
  }
  if (m) {
    drawerMember.value = m
    drawerVersion.value = version
  } else drawerVisible.value = false
}

const batchVisible = ref(false)
// Nothing is chosen when the dialog opens; '' is Inherit and clears the tier of every member.
const batchTier = ref<string>()
const batchSaving = ref(false)
const openBatch = () => {
  batchTier.value = undefined
  batchVisible.value = true
}
const onBatch = async () => {
  if (batchTier.value === undefined) return
  batchSaving.value = true
  try {
    const res = await batchMemberPolicies(props.workspaceId, {
      users: selected.value.map((r) => r.user),
      change: { tier: batchTier.value },
    })
    const failed = (res?.results ?? []).filter((r) => r.error)
    if (failed.length) {
      ElMessage.warning(
        `${failed.length} failed: ${failed.map((f) => `${f.user}: ${f.error}`).join('; ')}`,
      )
    } else {
      ElMessage.success('Tier set.')
    }
    batchVisible.value = false
  } catch (err) {
    console.error(err)
  } finally {
    batchSaving.value = false
    await reload()
  }
}

onMounted(() => {
  void reload()
})
</script>

<style scoped>
.section-title {
  margin: 16px 0 8px;
  font-size: 14px;
  font-weight: 600;
}
.custom {
  padding: 0 4px;
  border: 1px dashed var(--el-color-primary);
  border-radius: 4px;
}
</style>

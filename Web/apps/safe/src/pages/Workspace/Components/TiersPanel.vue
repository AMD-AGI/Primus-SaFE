<template>
  <div v-loading="loading" :element-loading-text="$loadingText">
    <div class="flex items-center justify-between mb-2">
      <h4 class="section-title m-0">Tiers</h4>
      <el-button v-if="isAdmin" type="primary" plain :icon="Plus" @click="openEdit('tier')"
        >New tier policy</el-button
      >
    </div>
    <div class="text-[12px] text-gray-400 mb-2">
      A tier is the default set of per-person limits. Bind it as a workspace default or team tier,
      or choose it for a member, on the Policies tab of a workspace. Editing a tier changes it for
      everyone who has it; members' custom values stay.
    </div>
    <el-table :data="tiers" row-key="key" size="default" empty-text="No tiers">
      <el-table-column label="Tier" min-width="200">
        <template #default="{ row }">
          <div class="flex flex-col">
            <span class="font-600">{{ row.label }}</span>
            <span v-if="row.label !== row.name" class="text-[12px] text-gray-400">{{
              row.name
            }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Order" width="80">
        <template #default="{ row }">{{
          row.order === Number.MAX_SAFE_INTEGER ? '—' : row.order
        }}</template>
      </el-table-column>
      <el-table-column label="Cluster" width="120">
        <template #default="{ row }">{{ row.cluster || 'all' }}</template>
      </el-table-column>
      <el-table-column label="Policies" min-width="380">
        <template #default="{ row }">
          <div v-for="p in row.policies" :key="p.name" class="flex items-center gap-2 py-1">
            <code class="text-[12px]">{{ p.name }}</code>
            <span class="text-[12px] text-gray-500">{{ policySummary(p) }}</span>
            <template v-if="isAdmin">
              <el-button link type="primary" size="small" @click="openEdit('tier', p)"
                >Edit</el-button
              >
              <el-button link type="danger" size="small" @click="onDelete(p)">Delete</el-button>
            </template>
          </div>
          <el-button
            v-if="isAdmin"
            link
            type="primary"
            size="small"
            @click="openEdit('tier', undefined, row)"
          >
            Add a policy to this tier
          </el-button>
        </template>
      </el-table-column>
      <el-table-column label="Used at" width="110">
        <template #default="{ row }">
          <el-button
            v-if="userStore.hasManagerAccess"
            link
            type="primary"
            @click="openReferences(row.label, row.policies)"
          >
            {{ row.references }}
          </el-button>
          <span v-else>{{ row.references }}</span>
        </template>
      </el-table-column>
    </el-table>

    <div class="flex items-center justify-between mt-6 mb-2">
      <h4 class="section-title m-0">Privileges</h4>
      <el-button v-if="isAdmin" type="primary" plain :icon="Plus" @click="openEdit('privilege')"
        >New privilege</el-button
      >
    </div>
    <el-table :data="privileges" size="default" empty-text="No privileges">
      <el-table-column label="Privilege" min-width="200">
        <template #default="{ row }">
          <div class="flex flex-col">
            <span class="font-600">{{ row.privilege?.name || row.name }}</span>
            <span class="text-[12px] text-gray-400">{{ row.name }}</span>
          </div>
        </template>
      </el-table-column>
      <el-table-column label="Rules" min-width="260">
        <template #default="{ row }">{{ policySummary(row) }}</template>
      </el-table-column>
      <el-table-column label="Workspace managers" width="170">
        <template #default="{ row }">
          <el-tag :type="isGrantable(row) ? 'success' : 'info'" size="small">
            {{ isGrantable(row) ? 'may grant' : 'system admins only' }}
          </el-tag>
        </template>
      </el-table-column>
      <el-table-column label="Used at" width="110">
        <template #default="{ row }">
          <el-button
            v-if="userStore.hasManagerAccess"
            link
            type="primary"
            @click="openReferences(row.privilege?.name || row.name, [row])"
          >
            {{ row.references ?? 0 }}
          </el-button>
          <span v-else>{{ row.references ?? '—' }}</span>
        </template>
      </el-table-column>
      <el-table-column v-if="isAdmin" label="Actions" width="130" fixed="right">
        <template #default="{ row }">
          <el-button link type="primary" @click="openEdit('privilege', row)">Edit</el-button>
          <el-button link type="danger" @click="onDelete(row)">Delete</el-button>
        </template>
      </el-table-column>
    </el-table>

    <PolicyEditDialog
      v-model:visible="editVisible"
      :mode="editMode"
      :policy="editPolicy"
      :tier-name="editTierName"
      :tier-cluster="editTierCluster"
      @saved="load"
    />

    <el-dialog v-model="refVisible" :title="`Where ${refTitle} is bound`" width="720px">
      <el-table :data="refs" size="small" empty-text="Not bound anywhere">
        <el-table-column prop="policy" label="Policy" min-width="140" />
        <el-table-column prop="targetKind" label="Kind" width="110" />
        <el-table-column prop="targetName" label="Name" min-width="160" />
        <el-table-column prop="set" label="Set" width="80" />
        <el-table-column label="Level" min-width="160">
          <template #default="{ row }"
            >{{ row.level }}{{ row.key ? ` · ${row.key}` : '' }}</template
          >
        </el-table-column>
      </el-table>
    </el-dialog>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { Plus } from '@element-plus/icons-vue'
import {
  deletePolicy,
  getPolicyReferences,
  listPolicies,
  type PolicyItem,
  type PolicyReference,
} from '@/services'
import { useUserStore } from '@/stores/user'
import PolicyEditDialog from './PolicyEditDialog.vue'
import {
  GRANTABLE_WORKSPACE_ADMIN,
  LABEL_GRANTABLE,
  groupTiers,
  kindsLabel,
  tierSummary,
  type TierOption,
} from './policyFormat'

const userStore = useUserStore()
const isAdmin = computed(() => userStore.isManager)

const loading = ref(false)
const tiers = ref<TierOption[]>([])
const privileges = ref<PolicyItem[]>([])

const isGrantable = (p: PolicyItem) => p.labels?.[LABEL_GRANTABLE] === GRANTABLE_WORKSPACE_ADMIN

const policySummary = (p: PolicyItem) =>
  `${tierSummary({ key: '', name: '', label: '', order: 0, policies: [p], references: 0 })} · ${kindsLabel(p.workloadKinds)}`

const load = async () => {
  loading.value = true
  try {
    const [tierList, privilegeList] = await Promise.all([
      listPolicies({ type: 'tier' }),
      listPolicies(
        userStore.hasManagerAccess ? { type: 'privilege' } : { type: 'privilege', grantable: true },
      ),
    ])
    tiers.value = groupTiers(tierList?.items ?? [])
    privileges.value = privilegeList?.items ?? []
  } catch (err) {
    console.error(err)
  } finally {
    loading.value = false
  }
}

const editVisible = ref(false)
const editMode = ref<'tier' | 'privilege'>('tier')
const editPolicy = ref<PolicyItem>()
const editTierName = ref('')
const editTierCluster = ref('')
// A tier given without a policy opens a new policy of that tier, in the tier's cluster.
const openEdit = (mode: 'tier' | 'privilege', policy?: PolicyItem, tier?: TierOption) => {
  editMode.value = mode
  editPolicy.value = policy
  editTierName.value = tier?.name ?? ''
  editTierCluster.value = tier?.cluster ?? ''
  editVisible.value = true
}

const onDelete = async (p: PolicyItem) => {
  const ok = await ElMessageBox.confirm(`Delete policy ${p.name}?`, 'Delete policy', {
    confirmButtonText: 'Delete',
    cancelButtonText: 'Cancel',
    type: 'warning',
  }).then(
    () => true,
    () => false,
  )
  if (!ok) return
  try {
    await deletePolicy(p.name)
    ElMessage.success('Deleted.')
    await load()
  } catch (err) {
    console.error(err)
  }
}

const refVisible = ref(false)
const refTitle = ref('')
const refs = ref<(PolicyReference & { policy: string })[]>([])
const openReferences = async (title: string, policies: PolicyItem[]) => {
  let lists
  try {
    lists = await Promise.all(policies.map((p) => getPolicyReferences(p.name)))
  } catch (err) {
    console.error(err)
    return
  }
  refTitle.value = title
  refs.value = lists.flatMap((l, i) =>
    (l?.references ?? []).map((r) => ({ ...r, policy: policies[i].name })),
  )
  refVisible.value = true
}

onMounted(load)
</script>

<style scoped>
.section-title {
  font-size: 14px;
  font-weight: 600;
}
</style>

<template>
  <div v-loading="loading" :element-loading-text="$loadingText">
    <div class="flex items-center justify-between mb-2">
      <h4 class="section-title m-0">Tiers</h4>
      <el-button v-if="isAdmin" type="primary" plain :icon="Plus" @click="openEdit()"
        >New tier</el-button
      >
    </div>
    <div class="text-[12px] text-gray-400 mb-2">
      A tier is the quota of one person: a policy labelled as a tier. Bind it as a workspace default
      or team tier, or choose it for a member, on the Policies tab of a workspace. Editing a tier
      changes it for everyone who has it; members' personal values stay.
    </div>
    <el-table :data="tiers" row-key="name" size="default" empty-text="No tiers">
      <el-table-column label="Tier" min-width="220">
        <template #default="{ row }">
          <div class="flex flex-col">
            <span class="font-600">{{ row.label }}</span>
            <code v-if="row.label !== row.name" class="text-[12px] text-gray-400">{{
              row.name
            }}</code>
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
      <el-table-column label="Rules" min-width="320">
        <template #default="{ row }">{{ tierSummary(row) }}</template>
      </el-table-column>
      <el-table-column label="Used at" width="110">
        <template #default="{ row }">
          <el-button
            v-if="userStore.hasManagerAccess"
            link
            type="primary"
            @click="openReferences(row.label, row.policy)"
          >
            {{ row.references }}
          </el-button>
          <span v-else>{{ row.references }}</span>
        </template>
      </el-table-column>
      <el-table-column v-if="isAdmin" label="Actions" width="130" fixed="right">
        <template #default="{ row }">
          <el-button link type="primary" @click="openEdit(row.policy)">Edit</el-button>
          <el-button link type="danger" @click="onDelete(row.policy)">Delete</el-button>
        </template>
      </el-table-column>
    </el-table>

    <PolicyEditDialog
      v-model:visible="editVisible"
      :policy="editPolicy"
      @saved="load"
      @conflict="onConflict"
    />

    <el-dialog
      v-model="refVisible"
      :title="`Where ${refTitle} is bound`"
      width="720px"
      append-to-body
    >
      <el-table :data="refs" size="small" empty-text="Not bound anywhere">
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
import { listTiers, tierSummary, type TierOption } from './policyFormat'

const userStore = useUserStore()
const isAdmin = computed(() => userStore.isManager)

const loading = ref(false)
const tiers = ref<TierOption[]>([])

const load = async () => {
  loading.value = true
  try {
    const res = await listPolicies({ type: 'tier' })
    tiers.value = listTiers(res?.items ?? [])
  } catch (err) {
    console.error(err)
  } finally {
    loading.value = false
  }
}

const editVisible = ref(false)
const editPolicy = ref<PolicyItem>()
const openEdit = (policy?: PolicyItem) => {
  editPolicy.value = policy
  editVisible.value = true
}

// After a conflict the dialog gets the tier read again, with its current version and reference
// count; a tier deleted meanwhile closes the dialog.
const onConflict = async (name: string) => {
  await load()
  const fresh = tiers.value.find((t) => t.policy.name === name)?.policy
  if (fresh) editPolicy.value = fresh
  else {
    editVisible.value = false
    ElMessage.warning(`Tier ${name} no longer exists.`)
  }
}

const onDelete = async (p: PolicyItem) => {
  const ok = await ElMessageBox.confirm(`Delete tier ${p.name}?`, 'Delete tier', {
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
const refs = ref<PolicyReference[]>([])
const openReferences = async (title: string, policy: PolicyItem) => {
  let list
  try {
    list = await getPolicyReferences(policy.name)
  } catch (err) {
    console.error(err)
    return
  }
  refTitle.value = title
  refs.value = list?.references ?? []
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

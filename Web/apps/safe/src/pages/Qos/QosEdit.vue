<template>
  <div>
    <el-text class="block textx-18 font-500" tag="b">{{ title }}</el-text>
    <el-text class="block mt-2" type="info">
      {{
        cloneFrom
          ? `Copied from ${cloneFrom}. Select the workspace this ceiling applies to.`
          : 'Resource totals and timeouts for one workspace. Memory is in Gi. Personal values are set on a user.'
      }}
    </el-text>
  </div>
  <el-card class="mt-6 safe-card" shadow="never" v-loading="loading">
    <el-form ref="formRef" :model="form" :rules="rules" label-width="140px">
      <el-form-item label="Workspace" prop="workspace" :required="isCreate">
        <el-select
          v-if="isCreate"
          v-model="form.workspace"
          filterable
          placeholder="Select a workspace"
          style="width: 280px"
        >
          <el-option
            v-for="item in availableWorkspaces"
            :key="item.workspaceId"
            :label="item.workspaceName || item.workspaceId"
            :value="item.workspaceId"
          />
        </el-select>
        <el-text v-else>{{ form.workspace }}</el-text>
      </el-form-item>
    </el-form>
    <QosScopeForm v-model="draft" :runtime-note="runtimeNote" />
    <el-divider content-position="left">Team ceilings (sum of all members)</el-divider>
    <el-alert
      class="mb-3"
      type="warning"
      :closable="false"
      show-icon
      title="A team ceiling is the total for all members of the team added together, not a limit for each member."
    />
    <el-text class="block mb-3" type="info">
      The CPU, memory and GPU used by every member of the team in this workspace are summed and checked against this
      total. A member of several teams counts toward each of them. A user's own ceiling in this workspace replaces the
      team total for that field. It is not applied when the identity service does not report the user's teams.
    </el-text>
    <div v-for="(row, index) in teamRows" :key="index" class="team-row">
      <div class="team-head">
        <el-input v-model="row.team" placeholder="Team id" style="width: 240px" />
        <el-text type="info" size="small">Total shared by all members of this team</el-text>
        <el-button link type="danger" @click="teamRows.splice(index, 1)">Remove</el-button>
      </div>
      <QosScopeForm v-model="row.draft" :show-runtime="false" />
    </div>
    <el-button size="small" @click="teamRows.push({ team: '', draft: emptyDraft() })">+ Add team</el-button>
    <div class="mt-4">
      <el-button type="primary" :loading="saving" @click="onSubmit">
        {{ isCreate ? 'Create' : 'Save' }}
      </el-button>
      <el-button @click="router.push('/qos')">Cancel</el-button>
    </div>
  </el-card>
</template>

<script lang="ts" setup>
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { ElMessage, type FormInstance, type FormRules } from 'element-plus'
import { useWorkspaceStore } from '@/stores/workspace'
import { createQos, getQos, listQos, updateQos } from '@/services/qos'
import {
  draftsToTeams,
  draftToScope,
  emptyDraft,
  scopeToDraft,
  teamsToDrafts,
  type QosBody,
  type ScopeDraft,
  type TeamDraft,
} from '@/services/qos/type'
import QosScopeForm from './QosScopeForm.vue'

const route = useRoute()
const router = useRouter()
const workspaceStore = useWorkspaceStore()

const isCreate = computed(() => route.path.endsWith('/create'))
const cloneFrom = computed(() => (isCreate.value ? String(route.query.from ?? '') : ''))
const title = computed(() => {
  if (cloneFrom.value) return 'Clone QoS'
  return isCreate.value ? 'Create QoS' : 'Edit QoS'
})
const loading = ref(false)
const saving = ref(false)
const formRef = ref<FormInstance>()
const form = reactive({ workspace: '' })
const rules: FormRules = {
  workspace: [{ required: true, message: 'Select a workspace', trigger: 'change' }],
}
const taken = ref<string[]>([])
const draft = ref<ScopeDraft>(emptyDraft())
const teamRows = ref<TeamDraft[]>([])
/** runtimeNote is set when the timeouts come from Policies; they are then read-only and sent back unchanged. */
const runtimeNote = ref('')

const availableWorkspaces = computed(() =>
  workspaceStore.items.filter((item) => item.workspaceId && !taken.value.includes(item.workspaceId)),
)

/** load prepares an empty create form, a clone with no workspace, or the ceiling being edited. */
const load = async () => {
  loading.value = true
  try {
    if (!workspaceStore.isFetched) await workspaceStore.fetchWorkspace()
    if (isCreate.value) {
      const res = await listQos()
      taken.value = (res.items ?? []).map((item) => item.name)
      runtimeNote.value = res.policyMaxRuntime ? 'Timeouts are set through Policies.' : ''
      form.workspace = ''
      teamRows.value = []
      draft.value = emptyDraft()
      if (cloneFrom.value) {
        const source = await getQos(cloneFrom.value)
        draft.value = scopeToDraft(res.policyMaxRuntime ? { maxResources: source.maxResources } : source)
        teamRows.value = teamsToDrafts(source.teams)
      }
      if (!cloneFrom.value) form.workspace = availableWorkspaces.value[0]?.workspaceId ?? ''
      return
    }
    const name = String(route.query.name ?? '')
    if (!name) {
      router.replace('/qos')
      return
    }
    form.workspace = name
    const current = await getQos(name)
    runtimeNote.value = current.maxRuntimeFromPolicies
      ? 'Timeouts of this workspace are set through Policies. The value shown no longer applies and is kept unchanged.'
      : ''
    draft.value = scopeToDraft(current)
    teamRows.value = teamsToDrafts(current.teams)
  } finally {
    loading.value = false
  }
}

/** onSubmit creates a ceiling or replaces the one being edited. */
const onSubmit = async () => {
  if (isCreate.value) {
    const valid = await formRef.value?.validate().catch(() => false)
    if (!valid) return
  }
  if (!form.workspace) return
  const names = teamRows.value.map((row) => row.team.trim()).filter(Boolean)
  if (new Set(names).size !== names.length) {
    ElMessage.warning('A team id is listed more than once')
    return
  }
  saving.value = true
  try {
    const body: QosBody = { ...(draftToScope(draft.value, !!runtimeNote.value) ?? {}) }
    const teams = draftsToTeams(teamRows.value)
    if (teams) body.teams = teams
    if (isCreate.value) {
      await createQos(form.workspace, body)
      ElMessage.success('Created')
    } else {
      await updateQos(form.workspace, body)
      ElMessage.success('Saved')
    }
    router.push('/qos')
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>

<style scoped>
.team-row {
  margin-bottom: 16px;
  padding: 12px;
  border: 1px solid var(--el-border-color-lighter);
  border-radius: 4px;
}
.team-head {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}
</style>

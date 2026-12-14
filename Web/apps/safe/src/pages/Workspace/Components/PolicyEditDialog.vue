<template>
  <el-dialog
    :model-value="visible"
    :title="`${policy ? 'Edit' : 'New'} ${mode === 'tier' ? 'tier' : 'privilege'}`"
    width="620px"
    destroy-on-close
    @update:model-value="(v: boolean) => emit('update:visible', v)"
  >
    <el-form label-width="150px" label-position="left">
      <el-form-item label="Policy name" required>
        <el-input
          v-model="form.name"
          :disabled="!!policy"
          placeholder="lowercase, e.g. advanced-1"
        />
      </el-form-item>
      <template v-if="mode === 'tier'">
        <el-form-item label="Tier name" required>
          <el-input v-model="form.tierName" placeholder="e.g. Advanced-1" />
          <div class="hint">
            Members are bound by tier name, so keep it unique in its cluster. A tier applies to
            every workload kind; set max runtime per scope below.
          </div>
        </el-form-item>
        <el-form-item label="Display name">
          <el-input v-model="form.displayName" placeholder="e.g. Advanced-1 · 2 nodes" />
        </el-form-item>
        <el-form-item label="Order">
          <el-input-number v-model="form.order" :min="0" controls-position="right" />
        </el-form-item>
        <el-form-item label="Cluster">
          <el-input v-model="form.cluster" placeholder="empty: offered in every cluster" />
        </el-form-item>
      </template>
      <template v-else>
        <el-form-item label="Privilege name" required>
          <el-input v-model="form.privilegeName" placeholder="e.g. No idle timeout" />
        </el-form-item>
        <el-form-item label="Workspace managers">
          <el-switch v-model="form.grantable" active-text="may grant it" />
        </el-form-item>
      </template>
      <el-form-item v-if="mode === 'privilege'" label="Workload kinds">
        <el-select
          v-model="form.kinds"
          multiple
          clearable
          filterable
          placeholder="every kind"
          style="width: 100%"
        >
          <el-option-group v-for="s in SCOPES" :key="s" :label="s">
            <el-option v-for="k in SCOPE_KINDS[s]" :key="k" :label="k" :value="k" />
          </el-option-group>
        </el-select>
      </el-form-item>
      <template v-if="mode === 'tier'">
        <el-form-item v-for="d in RESOURCE_DIMS" :key="d" :label="`${DIM_LABELS[d]} per person`">
          <el-input v-model="form.resources[d]" placeholder="empty: not set; -1: no limit" />
        </el-form-item>
      </template>
      <el-form-item v-for="s in runtimeScopes" :key="s" :label="`Max runtime · ${s}`">
        <div class="flex items-center gap-2">
          <el-switch v-model="form.runtime[s].custom" active-text="Set" inline-prompt />
          <template v-if="form.runtime[s].custom">
            <el-input-number
              v-model="form.runtime[s].hours"
              :min="1 / 60"
              :max="720"
              :disabled="form.runtime[s].unlimited"
              controls-position="right"
              style="width: 130px"
            />
            <span>hours</span>
            <el-checkbox v-model="form.runtime[s].unlimited">No limit</el-checkbox>
          </template>
          <span v-else class="hint">not set</span>
        </div>
      </el-form-item>
      <el-form-item label="Idle timeout">
        <el-input v-model="form.idleTime" placeholder="e.g. 2h; -1: none; empty: not set" />
      </el-form-item>
      <el-form-item label="Low utilization">
        <el-checkbox v-model="form.lowUtilExempt">Exempt from low utilization reclaim</el-checkbox>
      </el-form-item>
    </el-form>
    <el-alert
      v-if="policy?.references"
      type="warning"
      :closable="false"
      show-icon
      :title="`Bound at ${policy.references} places; everyone there gets the change.`"
    />
    <template #footer>
      <el-button @click="emit('update:visible', false)">Cancel</el-button>
      <el-button type="primary" :loading="saving" @click="onSave">Save</el-button>
    </template>
  </el-dialog>
</template>

<script lang="ts" setup>
import { computed, reactive, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { putPolicy, type PolicyItem, type PolicyRules, type PutPolicyReq } from '@/services'
import {
  ANNOTATION_DISPLAY_NAME,
  DIM_LABELS,
  GRANTABLE_WORKSPACE_ADMIN,
  LABEL_GRANTABLE,
  LABEL_TIER_CLUSTER,
  LABEL_TIER_ORDER,
  RESOURCE_DIMS,
  SCOPES,
  SCOPE_KINDS,
  fromRuntimeForm,
  toRuntimeForm,
} from './policyFormat'

const props = defineProps<{
  visible: boolean
  mode: 'tier' | 'privilege'
  policy?: PolicyItem
}>()
const emit = defineEmits<{ (e: 'update:visible', v: boolean): void; (e: 'saved'): void }>()

const emptyForm = () => ({
  name: '',
  tierName: '',
  displayName: '',
  order: undefined as number | undefined,
  cluster: '',
  privilegeName: '',
  grantable: false,
  kinds: [] as string[],
  resources: { gpu: '', cpu: '', memory: '' } as Record<string, string>,
  runtime: toRuntimeForm(),
  idleTime: '',
  lowUtilExempt: false,
})
const form = reactive(emptyForm())
const saving = ref(false)

// The server refuses a runtime scope none of whose kinds the policy applies to.
const runtimeScopes = computed(() =>
  props.mode === 'tier' || !form.kinds.length
    ? SCOPES
    : SCOPES.filter((s) => SCOPE_KINDS[s].some((k) => form.kinds.includes(k))),
)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    const p = props.policy
    Object.assign(form, emptyForm())
    if (!p) return
    const r = p.rules
    const order = Number(p.labels?.[LABEL_TIER_ORDER])
    Object.assign(form, {
      name: p.name,
      tierName: p.tier?.name ?? '',
      displayName: p.annotations?.[ANNOTATION_DISPLAY_NAME] ?? '',
      order: Number.isFinite(order) && p.labels?.[LABEL_TIER_ORDER] ? order : undefined,
      cluster: p.labels?.[LABEL_TIER_CLUSTER] ?? '',
      privilegeName: p.privilege?.name ?? '',
      grantable: p.labels?.[LABEL_GRANTABLE] === GRANTABLE_WORKSPACE_ADMIN,
      kinds: [...(p.workloadKinds ?? [])],
      resources: {
        gpu: r.maxResources?.gpu ?? '',
        cpu: r.maxResources?.cpu ?? '',
        memory: r.maxResources?.memory ?? '',
      },
      runtime: toRuntimeForm(r.maxRuntime),
      idleTime: r.idleTime ?? '',
      lowUtilExempt: !!r.lowUtilization?.disabled,
    })
  },
  { immediate: true },
)

// Builds the rules from the form, keeping rules the form does not show.
// Throws an Error naming the first value that is incomplete.
const buildRules = (): PolicyRules => {
  const rules: PolicyRules = { ...props.policy?.rules }
  if (props.mode === 'tier') {
    delete rules.maxResources
    const caps: Record<string, string> = {}
    for (const d of RESOURCE_DIMS) if (form.resources[d].trim()) caps[d] = form.resources[d].trim()
    if (Object.keys(caps).length) rules.maxResources = caps
  }
  const shown = runtimeScopes.value
  const runtime = fromRuntimeForm(
    Object.fromEntries(Object.entries(form.runtime).filter(([s]) => shown.includes(s))),
  )
  if (runtime) rules.maxRuntime = runtime
  else delete rules.maxRuntime
  if (form.idleTime.trim()) rules.idleTime = form.idleTime.trim()
  else delete rules.idleTime
  if (form.lowUtilExempt) rules.lowUtilization = { disabled: true }
  else if (rules.lowUtilization?.disabled) delete rules.lowUtilization
  return rules
}

const onSave = async () => {
  const name = form.name.trim()
  if (!/^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/.test(name)) {
    ElMessage.error('Policy name: lowercase letters, digits, "-" and "."')
    return
  }
  let rules: PolicyRules
  try {
    rules = buildRules()
  } catch (err) {
    ElMessage.error((err as Error).message)
    return
  }
  const body: PutPolicyReq = {
    resourceVersion: props.policy?.resourceVersion,
    workloadKinds: props.mode === 'privilege' && form.kinds.length ? form.kinds : undefined,
    rules,
    expectReferences: props.policy?.references,
  }
  if (props.mode === 'tier') {
    if (!form.tierName.trim()) {
      ElMessage.error('Enter a tier name')
      return
    }
    body.tier = { name: form.tierName.trim() }
    body.labels = {}
    if (form.order !== undefined && form.order !== null)
      body.labels[LABEL_TIER_ORDER] = String(form.order)
    if (form.cluster.trim()) body.labels[LABEL_TIER_CLUSTER] = form.cluster.trim()
    body.annotations = form.displayName.trim()
      ? { [ANNOTATION_DISPLAY_NAME]: form.displayName.trim() }
      : {}
  } else {
    if (!form.privilegeName.trim()) {
      ElMessage.error('Enter a privilege name')
      return
    }
    body.privilege = { name: form.privilegeName.trim() }
    body.labels = form.grantable ? { [LABEL_GRANTABLE]: GRANTABLE_WORKSPACE_ADMIN } : {}
  }
  saving.value = true
  try {
    await putPolicy(name, body)
    ElMessage.success('Saved.')
    emit('saved')
    emit('update:visible', false)
  } catch (err) {
    console.error(err)
  } finally {
    saving.value = false
  }
}
</script>

<style scoped>
.hint {
  font-size: 12px;
  color: var(--el-text-color-secondary);
  line-height: 1.4;
}
</style>

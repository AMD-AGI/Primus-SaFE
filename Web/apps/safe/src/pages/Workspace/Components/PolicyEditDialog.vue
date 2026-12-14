<template>
  <el-dialog
    :model-value="visible"
    :title="`${policy ? 'Edit' : 'New'} tier`"
    width="620px"
    append-to-body
    destroy-on-close
    @update:model-value="(v: boolean) => emit('update:visible', v)"
  >
    <el-form label-width="150px" label-position="left">
      <el-form-item label="Tier name" required>
        <el-input
          v-model="form.name"
          :disabled="!!policy"
          placeholder="lowercase, e.g. c1-gpu8-rt6h"
        />
        <div class="hint">
          The name of the tier's policy, which members are bound by. A tier applies to every
          workload kind; set max runtime per scope below.
        </div>
      </el-form-item>
      <el-form-item label="Display name">
        <el-input v-model="form.displayName" placeholder="e.g. GPU 8 · runtime 6h" />
      </el-form-item>
      <el-form-item label="Order">
        <el-input-number v-model="form.order" :min="0" controls-position="right" />
      </el-form-item>
      <el-form-item label="Cluster">
        <el-input v-model="form.cluster" placeholder="empty: offered in every cluster" />
      </el-form-item>
      <el-form-item v-for="d in RESOURCE_DIMS" :key="d" :label="`${DIM_LABELS[d]} per person`">
        <el-input v-model="form.resources[d]" placeholder="empty: not set; -1: no limit" />
      </el-form-item>
      <el-form-item v-for="s in SCOPES" :key="s" :label="`Max runtime · ${s}`">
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
      <el-form-item label="Sandbox idle time">
        <el-input v-model="form.idleTime" placeholder="e.g. 2h; -1: none; empty: not set" />
      </el-form-item>
      <el-form-item label="Low utilization">
        <el-checkbox v-model="form.lowUtilExempt">Exempt from low utilization reclaim</el-checkbox>
      </el-form-item>
    </el-form>
    <el-alert
      v-if="stale"
      class="mb-2"
      type="warning"
      :closable="false"
      show-icon
      title="Someone else changed this tier or where it is bound. Loading the latest values; review them and save again."
    />
    <el-alert
      v-if="policy?.references"
      type="warning"
      :closable="false"
      show-icon
      :title="`Bound at ${policy.references} places; everyone there gets the change.`"
    />
    <template #footer>
      <el-button @click="emit('update:visible', false)">Cancel</el-button>
      <el-button type="primary" :loading="saving" :disabled="stale" @click="onSave">Save</el-button>
    </template>
  </el-dialog>
</template>

<script lang="ts" setup>
import { reactive, ref, watch } from 'vue'
import axios from 'axios'
import { ElMessage } from 'element-plus'
import { putPolicy, type PolicyItem, type PolicyRules, type PutPolicyReq } from '@/services'
import { statusOf } from '@/utils/httpStatus'
import {
  ANNOTATION_DISPLAY_NAME,
  DIM_LABELS,
  LABEL_TIER,
  LABEL_TIER_CLUSTER,
  LABEL_TIER_ORDER,
  RESOURCE_DIMS,
  SCOPES,
  fromRuntimeForm,
  toRuntimeForm,
} from './policyFormat'

const props = defineProps<{
  visible: boolean
  policy?: PolicyItem
}>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'saved'): void
  (e: 'conflict', name: string): void
}>()

const emptyForm = () => ({
  name: '',
  displayName: '',
  order: undefined as number | undefined,
  cluster: '',
  resources: { gpu: '', cpu: '', memory: '' } as Record<string, string>,
  runtime: toRuntimeForm(),
  idleTime: '',
  lowUtilExempt: false,
})
const form = reactive(emptyForm())
const saving = ref(false)
// Set after a conflict until the parent passes the tier read again, so the values, version and
// reference count read before the conflict are never saved over the other change.
const stale = ref(false)

watch(
  () => [props.visible, props.policy] as const,
  ([v]) => {
    if (!v) return
    stale.value = false
    const p = props.policy
    Object.assign(form, emptyForm())
    if (!p) return
    const r = p.rules
    const order = Number(p.labels?.[LABEL_TIER_ORDER])
    Object.assign(form, {
      name: p.name,
      displayName: p.annotations?.[ANNOTATION_DISPLAY_NAME] ?? '',
      order: Number.isFinite(order) && p.labels?.[LABEL_TIER_ORDER] ? order : undefined,
      cluster: p.labels?.[LABEL_TIER_CLUSTER] ?? '',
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
  delete rules.maxResources
  const caps: Record<string, string> = {}
  for (const d of RESOURCE_DIMS) if (form.resources[d].trim()) caps[d] = form.resources[d].trim()
  if (Object.keys(caps).length) rules.maxResources = caps
  const runtime = fromRuntimeForm(form.runtime)
  if (runtime) rules.maxRuntime = runtime
  else delete rules.maxRuntime
  if (form.idleTime.trim()) rules.idleTime = form.idleTime.trim()
  else delete rules.idleTime
  if (form.lowUtilExempt) rules.lowUtilization = { disabled: true }
  else if (rules.lowUtilization?.disabled) delete rules.lowUtilization
  return rules
}

const onSave = async () => {
  if (stale.value) return
  const name = form.name.trim()
  if (!/^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$/.test(name)) {
    ElMessage.error('Tier name: lowercase letters, digits, "-" and "."')
    return
  }
  let rules: PolicyRules
  try {
    rules = buildRules()
  } catch (err) {
    ElMessage.error((err as Error).message)
    return
  }
  const labels: Record<string, string> = { [LABEL_TIER]: 'true' }
  if (form.order !== undefined && form.order !== null) labels[LABEL_TIER_ORDER] = String(form.order)
  if (form.cluster.trim()) labels[LABEL_TIER_CLUSTER] = form.cluster.trim()
  const body: PutPolicyReq = {
    resourceVersion: props.policy?.resourceVersion,
    rules,
    labels,
    annotations: form.displayName.trim()
      ? { [ANNOTATION_DISPLAY_NAME]: form.displayName.trim() }
      : {},
    expectReferences: props.policy?.references,
  }
  saving.value = true
  try {
    await putPolicy(name, body)
    ElMessage.success('Saved.')
    emit('saved')
    emit('update:visible', false)
  } catch (err) {
    if (statusOf(err) === 409) {
      if (props.policy) {
        stale.value = true
        emit('conflict', props.policy.name)
      } else {
        const body = axios.isAxiosError(err) ? err.response?.data : undefined
        ElMessage.error(body?.errorMessage || body?.message || `Tier ${name} already exists.`)
      }
    }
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

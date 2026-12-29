<template>
  <el-drawer v-model="visible" :title="title" size="760px" @open="reset">
    <el-form
      ref="formRef"
      :model="form"
      :rules="rules"
      :disabled="!userStore.isManager"
      label-width="130px"
    >
      <el-form-item label="Name" prop="name">
        <el-input v-model="form.name" :disabled="!isNew" placeholder="gpu-hang" />
      </el-form-item>
      <el-form-item label="Type">
        <el-radio-group v-model="form.type">
          <el-radio-button value="metric">Metric</el-radio-button>
          <el-radio-button value="log">Log</el-radio-button>
        </el-radio-group>
      </el-form-item>
      <el-form-item label="Severity">
        <el-select v-model="form.severity" class="w-40">
          <el-option v-for="s in SEVERITIES" :key="s" :label="s" :value="s" />
        </el-select>
      </el-form-item>
      <el-form-item label="Enabled">
        <el-switch
          :model-value="!form.disabled"
          @update:model-value="(v: string | number | boolean) => (form.disabled = !v)"
        />
      </el-form-item>
      <el-form-item label="Clusters" prop="clusters">
        <ClusterTargetInput :key="openCount" v-model="form.clusters" />
      </el-form-item>

      <template v-if="form.type === 'metric'">
        <el-form-item label="Expression" prop="metric.expr">
          <el-input
            v-model="form.metric.expr"
            type="textarea"
            :rows="3"
            class="font-mono"
            placeholder='increase(kernel_error_events_total{error_type="gpu_hang"}[5m]) > 0'
          />
        </el-form-item>
        <el-form-item label="For">
          <el-input v-model="form.metric.for" class="w-32" placeholder="1m" />
          <el-text class="ml-3" type="info" size="small">
            How long the expression holds before the alert fires
          </el-text>
        </el-form-item>
        <el-form-item label="Keep firing for">
          <el-input v-model="form.metric.keepFiringFor" class="w-32" placeholder="5m" />
        </el-form-item>
      </template>
      <template v-else>
        <el-form-item label="Source">
          <el-radio-group v-model="form.log.source">
            <el-radio-button value="event">Kubernetes events</el-radio-button>
            <el-radio-button value="container">Container logs</el-radio-button>
          </el-radio-group>
        </el-form-item>
        <el-form-item label="Field">
          <el-select v-model="form.log.targetField" class="w-56">
            <el-option
              v-for="f in LOG_TARGET_FIELDS[form.log.source]"
              :key="f"
              :label="f"
              :value="f"
            />
          </el-select>
        </el-form-item>
        <el-form-item label="Pattern" prop="log.pattern">
          <div class="flex w-full gap-2">
            <el-select v-model="form.log.patternType" class="w-32">
              <el-option label="contains" value="contains" />
              <el-option label="regex" value="regex" />
            </el-select>
            <el-input v-model="form.log.pattern" class="flex-1" placeholder="OOMKilled" />
          </div>
        </el-form-item>
        <el-form-item label="Threshold">
          <el-input-number v-model="form.log.threshold" :min="1" />
          <span class="mx-3">matches in</span>
          <el-input v-model="form.log.window" class="w-24" placeholder="5m" />
        </el-form-item>
      </template>

      <el-form-item label="Check">
        <div class="w-full">
          <div class="flex gap-2">
            <el-input
              v-if="form.type === 'log'"
              v-model="sample"
              class="flex-1"
              placeholder="A sample value of the field, to test the pattern"
            />
            <el-button :loading="validating" @click="validate">Validate</el-button>
          </div>
          <el-alert
            v-if="validation"
            class="mt-2"
            :type="validation.valid ? 'success' : 'error'"
            :title="validationTitle"
            :closable="false"
          >
            <div v-for="e in validation.errors ?? []" :key="e">{{ e }}</div>
          </el-alert>
        </div>
      </el-form-item>

      <el-form-item label="Subject">
        <div class="flex w-full gap-2">
          <el-input v-model="form.subject.key" placeholder="Label, e.g. node" />
          <el-input v-model="form.subject.title" placeholder="Title, e.g. Node" />
        </div>
      </el-form-item>
      <el-form-item label="Labels">
        <KeyValueList
          v-model="form.labels"
          add-button-text="Add label"
          info="Added to every alert of this rule"
        />
      </el-form-item>
      <el-form-item label="Annotations">
        <KeyValueList
          v-model="form.annotations"
          add-button-text="Add annotation"
          info="summary and description are shown with the alert; values may use {{ $labels.node }}"
        />
      </el-form-item>
      <el-form-item label="Channels">
        <el-select
          v-model="form.notification.channels"
          multiple
          filterable
          class="w-full"
          placeholder="None: alerts are recorded but sent to no channel"
          @change="dropUnofferedTemplate"
        >
          <el-option
            v-for="c in channels"
            :key="c.name"
            :label="`${c.name} (${c.type})`"
            :value="c.name"
          />
        </el-select>
      </el-form-item>
      <el-form-item label="Template">
        <el-select
          v-model="form.notification.template"
          clearable
          class="w-full"
          placeholder="Each channel's default"
          :disabled="!templatesOffered.length"
        >
          <el-option
            v-for="t in templatesOffered"
            :key="t.name"
            :label="`${t.name} (${t.channelType})`"
            :value="t.name"
          />
        </el-select>
        <el-text type="info" size="small">
          Templates of the channels' type. Channels of different types each use their default.
        </el-text>
      </el-form-item>
      <el-form-item label="Isolate node">
        <el-switch v-model="form.fault.isolate" />
        <el-text class="ml-3" type="info" size="small">
          {{
            form.fault.isolate || !form.fault.recordOnly
              ? 'While an alert fires, no new workload is scheduled on its node'
              : 'Off: each node with alerts gets a fault, but is not isolated'
          }}
        </el-text>
      </el-form-item>
      <el-form-item v-if="form.fault.isolate" label="Undo isolation">
        <el-switch v-model="form.fault.autoRepair" />
        <el-text class="ml-3" type="info" size="small">
          {{
            form.fault.autoRepair
              ? "Automatically, 5 minutes after all the node's alerts resolve"
              : 'Only when a person stops the fault'
          }}
        </el-text>
      </el-form-item>
    </el-form>
    <template #footer>
      <el-button @click="visible = false">{{ userStore.isManager ? 'Cancel' : 'Close' }}</el-button>
      <el-button v-if="userStore.isManager" type="primary" :loading="saving" @click="save">
        Save
      </el-button>
    </template>
  </el-drawer>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { ElMessage, type FormInstance, type FormRules } from 'element-plus'
import KeyValueList from '@/components/Base/KeyValueList.vue'
import {
  createAlertRule,
  listChannels,
  listTemplates,
  replaceAlertRule,
  validateAlertRule,
} from '@/services/alert'
import type {
  AlertRuleSpec,
  ClusterTarget,
  NotificationChannel,
  NotificationTemplate,
  ValidateRuleResp,
} from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { SEVERITIES } from '../alertView'
import {
  FAULT_RULE_NAME_MAX,
  LOG_TARGET_FIELDS,
  RULE_NAME_PATTERN,
  faultOf,
  ruleFormOf,
  ruleSpecOf,
  templatesForChannels,
  type RuleForm,
} from '../ruleForm'
import ClusterTargetInput from './ClusterTargetInput.vue'

const visible = defineModel<boolean>({ required: true })
/** `rule` fills the form; a clone is a new rule filled from an existing one. */
const props = defineProps<{ rule?: AlertRuleSpec; isNew: boolean }>()
const emit = defineEmits<{ saved: [] }>()

const userStore = useUserStore()

const formRef = ref<FormInstance>()
const form = reactive<RuleForm>(ruleFormOf())
const channels = ref<NotificationChannel[]>([])
const templates = ref<NotificationTemplate[]>([])
const sample = ref('')
const validation = ref<ValidateRuleResp>()
const validating = ref(false)
const saving = ref(false)
const openCount = ref(0)

const title = computed(() =>
  props.isNew ? 'New Rule' : userStore.isManager ? `Edit ${form.name}` : form.name,
)

const validationTitle = computed(() => {
  const v = validation.value
  if (!v?.valid) return 'The rule is not valid'
  if (v.sampleMatched === undefined) return 'The rule is valid'
  return v.sampleMatched ? 'Valid, and the sample matches' : 'Valid, but the sample does not match'
})

const templatesOffered = computed(() =>
  templatesForChannels(form.notification.channels, channels.value, templates.value),
)

const dropUnofferedTemplate = () => {
  const { template } = form.notification
  if (!templatesOffered.value.some((t) => t.name === template)) form.notification.template = ''
}

const reset = async () => {
  Object.assign(form, ruleFormOf(props.rule))
  sample.value = ''
  validation.value = undefined
  openCount.value++
  formRef.value?.clearValidate()
  const [c, t] = await Promise.all([listChannels({ limit: 500 }), listTemplates({ limit: 500 })])
  channels.value = c.items ?? []
  templates.value = t.items ?? []
}

watch(
  () => form.log.source,
  (source) => {
    const fields = LOG_TARGET_FIELDS[source]
    if (!fields.includes(form.log.targetField)) form.log.targetField = fields[0]
  },
)

const rules: FormRules = {
  name: [
    { required: true, whitespace: true, message: 'Enter a name' },
    {
      pattern: RULE_NAME_PATTERN,
      message:
        'Lowercase letters, digits and hyphens, starting and ending with a letter or digit, at most 63 characters',
    },
    {
      validator: (_rule, v: string, cb) =>
        faultOf(form.fault) && v.trim().length > FAULT_RULE_NAME_MAX
          ? cb(new Error(`At most ${FAULT_RULE_NAME_MAX} characters for a rule that makes faults`))
          : cb(),
    },
  ],
  clusters: [
    {
      validator: (_rule, v: ClusterTarget, cb) =>
        v.names?.length ||
        Object.keys(v.selector?.matchLabels ?? {}).length ||
        v.selector?.matchExpressions?.length
          ? cb()
          : cb(new Error('Select clusters by name or by labels')),
    },
  ],
  'metric.expr': [{ required: true, whitespace: true, message: 'Enter an expression' }],
  'log.pattern': [{ required: true, whitespace: true, message: 'Enter a pattern' }],
}

const validate = async () => {
  validating.value = true
  try {
    validation.value = await validateAlertRule({
      ...ruleSpecOf(form),
      ...(form.type === 'log' && sample.value ? { sample: sample.value } : {}),
    })
  } finally {
    validating.value = false
  }
}

const save = async () => {
  if (!(await formRef.value?.validate().catch(() => false))) return
  saving.value = true
  try {
    const spec = ruleSpecOf(form)
    await (props.isNew ? createAlertRule(spec) : replaceAlertRule(spec))
    ElMessage.success(props.isNew ? 'Rule created' : 'Rule saved')
    visible.value = false
    emit('saved')
  } finally {
    saving.value = false
  }
}
</script>

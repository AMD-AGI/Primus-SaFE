<template>
  <el-drawer v-model="visible" :title="title" size="900px" @open="reset">
    <el-form
      ref="formRef"
      :model="form"
      :rules="rules"
      :disabled="!userStore.isManager"
      label-width="120px"
    >
      <el-form-item label="Name" prop="name">
        <el-input v-model="form.name" :disabled="!isNew" placeholder="gpu-card" />
      </el-form-item>
      <el-form-item label="Channel Type">
        <el-radio-group v-model="form.channelType" :disabled="!isNew">
          <el-radio-button v-for="t in CHANNEL_TYPES" :key="t.value" :value="t.value">
            {{ t.label }}
          </el-radio-button>
        </el-radio-group>
      </el-form-item>
      <el-form-item label="Format">
        <el-radio-group v-model="form.format">
          <el-radio-button value="json">JSON</el-radio-button>
          <el-radio-button value="text">Text</el-radio-button>
        </el-radio-group>
        <el-text v-if="form.format === 'json'" class="ml-3" type="info" size="small">
          The output must be valid JSON
        </el-text>
      </el-form-item>
      <el-form-item label="Body" prop="body">
        <el-input
          ref="bodyRef"
          v-model="form.body"
          type="textarea"
          :rows="14"
          class="font-mono"
          spellcheck="false"
        />
      </el-form-item>
      <el-form-item label="Variables">
        <div class="flex flex-wrap gap-2">
          <el-tooltip
            v-for="v in TEMPLATE_VARIABLES"
            :key="v.expr"
            :content="v.note"
            placement="top"
          >
            <el-button size="small" class="!ml-0 font-mono" @click="insert(v.expr)">
              {{ v.expr }}
            </el-button>
          </el-tooltip>
        </div>
        <el-text type="info" size="small">
          Click to insert at the cursor{{ form.format === 'json' ? ', escaped with | json' : '' }}.
          Alerts of one rule that fire or resolve together reach a channel, other than a webhook, in
          one notification: hover a variable for what it holds there.
        </el-text>
      </el-form-item>
      <el-form-item label="Preview">
        <div class="w-full">
          <div class="flex items-center gap-2">
            <el-select v-model="sample.state" class="w-32">
              <el-option label="firing" value="firing" />
              <el-option label="resolved" value="resolved" />
            </el-select>
            <el-select v-model="sample.severity" class="w-32">
              <el-option v-for="s in SEVERITIES" :key="s" :label="s" :value="s" />
            </el-select>
            <el-button :loading="previewing" @click="runPreview">Preview</el-button>
            <el-text type="info" size="small">With a sample alert</el-text>
          </div>
          <template v-if="preview">
            <el-alert
              v-if="!preview.valid"
              class="mt-2"
              type="error"
              title="The output is not valid"
              :closable="false"
            >
              <div v-for="e in preview.errors ?? []" :key="e">{{ e }}</div>
            </el-alert>
            <pre
              class="mt-2 mb-0 max-h-80 overflow-auto whitespace-pre-wrap break-all rounded p-3 font-mono text-[12px] bg-[var(--el-fill-color-light)]"
              >{{ preview.rendered }}</pre
            >
          </template>
        </div>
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
import { computed, nextTick, reactive, ref } from 'vue'
import { ElMessage, type FormInstance, type FormRules, type InputInstance } from 'element-plus'
import { createTemplate, previewTemplate, replaceTemplate } from '@/services/alert'
import type {
  AlertSeverity,
  AlertState,
  NotificationTemplate,
  PreviewTemplateResp,
  TemplateSpec,
} from '@/services/alert/type'
import { useUserStore } from '@/stores/user'
import { SEVERITIES } from '../alertView'
import { CHANNEL_TYPES, TEMPLATE_VARIABLES, variableSnippet } from '../notification'

const visible = defineModel<boolean>({ required: true })
/** Without `template` the drawer creates one. */
const props = defineProps<{ template?: NotificationTemplate }>()
const emit = defineEmits<{ saved: [] }>()

const userStore = useUserStore()

const formRef = ref<FormInstance>()
const bodyRef = ref<InputInstance>()
const form = reactive<TemplateSpec>({ name: '', channelType: 'teams', format: 'json', body: '' })
const sample = reactive<{ state: AlertState; severity: AlertSeverity }>({
  state: 'firing',
  severity: 'critical',
})
const preview = ref<PreviewTemplateResp>()
const previewing = ref(false)
const saving = ref(false)

const isNew = computed(() => !props.template)
const title = computed(() =>
  isNew.value ? 'New Template' : userStore.isManager ? `Edit ${form.name}` : form.name,
)

const reset = () => {
  const t = props.template
  Object.assign(form, {
    name: t?.name ?? '',
    channelType: t?.channelType ?? 'teams',
    format: t?.format ?? 'json',
    body: t?.body ?? '',
    resourceVersion: t?.resourceVersion,
  })
  preview.value = undefined
  formRef.value?.clearValidate()
}

const rules: FormRules = {
  name: [{ required: true, whitespace: true, message: 'Enter a name' }],
  body: [{ required: true, whitespace: true, message: 'Enter a body' }],
}

const insert = async (expr: string) => {
  const el = bodyRef.value?.textarea
  const snippet = variableSnippet(expr, form.format)
  const start = el?.selectionStart ?? form.body.length
  const end = el?.selectionEnd ?? start
  form.body = form.body.slice(0, start) + snippet + form.body.slice(end)
  await nextTick()
  el?.focus()
  el?.setSelectionRange(start + snippet.length, start + snippet.length)
}

const runPreview = async () => {
  previewing.value = true
  try {
    preview.value = await previewTemplate({
      channelType: form.channelType,
      format: form.format,
      body: form.body,
      alert: { ...sample },
    })
  } finally {
    previewing.value = false
  }
}

const save = async () => {
  if (!(await formRef.value?.validate().catch(() => false))) return
  saving.value = true
  try {
    const spec = { ...form, name: form.name.trim() }
    await (isNew.value ? createTemplate(spec) : replaceTemplate(spec))
    ElMessage.success(isNew.value ? 'Template created' : 'Template saved')
    visible.value = false
    emit('saved')
  } finally {
    saving.value = false
  }
}
</script>

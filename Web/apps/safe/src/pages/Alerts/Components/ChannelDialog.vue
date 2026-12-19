<template>
  <el-dialog
    v-model="visible"
    :title="channel ? `Edit ${channel.name}` : 'New Channel'"
    width="640"
    @open="reset"
  >
    <el-form ref="formRef" :model="form" :rules="rules" label-width="140px">
      <el-form-item label="Name" prop="name">
        <el-input v-model="form.name" :disabled="!!channel" placeholder="teams-infra" />
      </el-form-item>
      <el-form-item label="Type">
        <el-radio-group v-model="form.type" :disabled="!!channel">
          <el-radio-button v-for="t in CHANNEL_TYPES" :key="t.value" :value="t.value">
            {{ t.label }}
          </el-radio-button>
        </el-radio-group>
      </el-form-item>
      <el-form-item v-if="form.type === 'email'" label="Recipients" prop="recipients">
        <el-select
          v-model="form.recipients"
          multiple
          filterable
          allow-create
          default-first-option
          :reserve-keyword="false"
          class="w-full"
          placeholder="Type an address and press Enter"
        />
      </el-form-item>
      <el-form-item v-else label="URL" prop="url">
        <div v-if="form.url === undefined" class="flex items-center gap-2">
          <el-tag v-if="channel?.urlUnreadable" type="warning" effect="plain">
            Could not be read
          </el-tag>
          <el-tag v-else type="success" effect="plain">Set</el-tag>
          <el-button link type="primary" @click="form.url = ''">Replace</el-button>
        </div>
        <el-input v-else v-model="form.url" type="password" show-password placeholder="https://" />
      </el-form-item>
      <el-form-item label="Default template">
        <el-select v-model="form.defaultTemplate" clearable class="w-full" placeholder="None">
          <el-option v-for="t in templatesOfType" :key="t.name" :label="t.name" :value="t.name" />
        </el-select>
      </el-form-item>
      <el-form-item label="Enabled">
        <el-switch
          :model-value="!form.disabled"
          @update:model-value="(v: string | number | boolean) => (form.disabled = !v)"
        />
      </el-form-item>
      <el-form-item label="Default channel">
        <el-switch v-model="form.default" />
        <el-text type="info" size="small" class="ml-3">
          Receives the alerts that come from no rule: node checks and the data plane's own alerts
        </el-text>
      </el-form-item>
    </el-form>
    <template #footer>
      <el-button @click="visible = false">Cancel</el-button>
      <el-button type="primary" :loading="saving" @click="save">Save</el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import { ElMessage, type FormInstance, type FormRules } from 'element-plus'
import { createChannel, listTemplates, replaceChannel } from '@/services/alert'
import type { NotificationChannel, NotificationTemplate } from '@/services/alert/type'
import { CHANNEL_TYPES, channelFormOf, channelSpecOfForm, type ChannelForm } from '../notification'

const visible = defineModel<boolean>({ required: true })
/** The channel being edited; none for a new one. */
const props = defineProps<{ channel?: NotificationChannel }>()
const emit = defineEmits<{ saved: [] }>()

const formRef = ref<FormInstance>()
const form = reactive<ChannelForm>(channelFormOf())
const templates = ref<NotificationTemplate[]>([])
const saving = ref(false)

const templatesOfType = computed(() => templates.value.filter((t) => t.channelType === form.type))

const reset = async () => {
  Object.assign(form, channelFormOf(props.channel))
  formRef.value?.clearValidate()
  templates.value = (await listTemplates({ limit: 500 })).items ?? []
}

const rules: FormRules = {
  name: [{ required: true, whitespace: true, message: 'Enter a name' }],
  // Undefined while the address already set is kept.
  url: [
    {
      validator: (_rule, v: string | undefined, cb) =>
        v === undefined || v.trim() ? cb() : cb(new Error('Enter the address to send to')),
    },
  ],
  recipients: [{ type: 'array', required: true, message: 'Add at least one address' }],
}

const save = async () => {
  if (!(await formRef.value?.validate().catch(() => false))) return
  saving.value = true
  try {
    const spec = channelSpecOfForm(form)
    await (props.channel ? replaceChannel(spec) : createChannel(spec))
    ElMessage.success(props.channel ? 'Channel saved' : 'Channel created')
    visible.value = false
    emit('saved')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <el-dialog v-model="visible" title="New Silence" width="680" @open="reset">
    <el-form ref="formRef" :model="form" :rules="rules" label-width="100px">
      <el-form-item label="Name" prop="name">
        <el-input v-model="form.name" placeholder="maint-gpu942b" />
      </el-form-item>
      <el-form-item label="Matchers" prop="matchers">
        <div class="w-full">
          <div v-for="(m, i) in form.matchers" :key="i" class="flex items-center gap-2 mb-2">
            <el-input v-model="m.name" placeholder="Label, e.g. alertname" class="flex-1" />
            <el-select v-model="m.isRegex" class="w-24">
              <el-option label="=" :value="false" />
              <el-option label="=~" :value="true" />
            </el-select>
            <el-input
              v-model="m.value"
              :placeholder="m.isRegex ? 'Regular expression' : 'Value'"
              class="flex-1"
            />
            <el-button
              :icon="Delete"
              text
              :disabled="form.matchers.length === 1"
              @click="form.matchers.splice(i, 1)"
            />
          </div>
          <el-button
            :icon="Plus"
            text
            type="primary"
            @click="form.matchers.push({ name: '', value: '', isRegex: false })"
          >
            Add matcher
          </el-button>
        </div>
      </el-form-item>
      <el-form-item label="Starts" prop="startsAt">
        <el-date-picker v-model="form.startsAt" type="datetime" :clearable="false" />
      </el-form-item>
      <el-form-item label="Ends" prop="endsAt">
        <el-date-picker v-model="form.endsAt" type="datetime" :clearable="false" />
      </el-form-item>
      <el-form-item label="Comment" prop="comment">
        <el-input
          v-model="form.comment"
          type="textarea"
          :rows="2"
          placeholder="Why these alerts are silenced"
        />
      </el-form-item>
    </el-form>
    <template #footer>
      <el-button @click="visible = false">Cancel</el-button>
      <el-button type="primary" :loading="saving" @click="submit">Create</el-button>
    </template>
  </el-dialog>
</template>

<script setup lang="ts">
import { reactive, ref } from 'vue'
import { ElMessage, type FormInstance, type FormItemRule } from 'element-plus'
import { Delete, Plus } from '@element-plus/icons-vue'
import { createSilence } from '@/services/alert'
import type { Silence, SilenceMatcher } from '@/services/alert/type'
import { newSilenceForm, silenceSpecOf, type SilenceForm } from '../alertView'

const visible = defineModel<boolean>({ required: true })
const props = defineProps<{ from?: Pick<Silence, 'matchers' | 'comment'> }>()
const emit = defineEmits<{ created: [] }>()

const formRef = ref<FormInstance>()
const form = reactive<SilenceForm>(newSilenceForm())
const saving = ref(false)

const reset = () => {
  Object.assign(form, newSilenceForm(props.from))
  formRef.value?.clearValidate()
}

const rules: Partial<Record<keyof SilenceForm, FormItemRule[]>> = {
  name: [{ required: true, whitespace: true, message: 'Enter a name' }],
  // A silence without matchers would hold back every alert.
  matchers: [
    {
      validator: (_rule, v: SilenceMatcher[], cb) =>
        v.length && v.every((m) => m.name.trim() && m.value)
          ? cb()
          : cb(new Error('Add at least one matcher, each with a label and a value')),
    },
  ],
  endsAt: [
    {
      validator: (_rule, v: Date, cb) =>
        v > form.startsAt ? cb() : cb(new Error('The silence must end after it starts')),
    },
  ],
  comment: [{ required: true, whitespace: true, message: 'Say why these alerts are silenced' }],
}

const submit = async () => {
  if (!(await formRef.value?.validate().catch(() => false))) return
  saving.value = true
  try {
    await createSilence(silenceSpecOf(form))
    ElMessage.success('Silence created')
    visible.value = false
    emit('created')
  } finally {
    saving.value = false
  }
}
</script>
